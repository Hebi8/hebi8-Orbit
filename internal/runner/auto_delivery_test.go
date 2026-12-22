package runner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func initTestGitRepoAndMirror(t *testing.T) (repoDir, mirrorDir, baseSHA string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir = filepath.Join(tmp, "repo")
	mirrorDir = filepath.Join(tmp, "mirror.git")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit(repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repoDir, "add", ".")
	runGit(repoDir, "commit", "-m", "initial")
	baseSHA = runGit(repoDir, "rev-parse", "HEAD")

	if err := gitops.EnsureBareMirror(ctx, mirrorDir); err != nil {
		t.Fatalf("ensure bare mirror: %v", err)
	}
	return repoDir, mirrorDir, baseSHA
}

func TestWorktreeAutoDeliver_AfterMidTurnDeliverAndErrorNotClean(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repoDir, mirrorDir, baseSHA := initTestGitRepoAndMirror(t)
	dataDir := t.TempDir()

	drv := &stubAdapterDriver{}
	r, err := New(ctx, Config{
		MachineID:  "test-node",
		DataDir:    dataDir,
		SocketPath: "none",
		Driver:     drv,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	// Scenario A: Agent runs mid-turn `orbit deliver` for file A, then modifies file B before end_turn.
	// Auto-wrapup MUST detect new changes relative to the mid-turn delivery and publish a second delivery!
	drv.onPrompt = func(pctx context.Context, _ acp.SessionId, wt, _ string) (acp.PromptResponse, error) {
		if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("part 1\n"), 0o644); err != nil {
			t.Errorf("write a.txt: %v", err)
		}
		if _, err := r.HandleLocalDeliver(pctx, LocalDeliverRequest{
			AttemptID: "att_mid_1",
			Summary:   "mid-turn checkpoint",
			Final:     false,
		}); err != nil {
			t.Errorf("mid-turn deliver failed: %v", err)
		}
		// Make additional edits AFTER mid-turn deliver!
		if err := os.WriteFile(filepath.Join(wt, "b.txt"), []byte("part 2 after deliver\n"), 0o644); err != nil {
			t.Errorf("write b.txt: %v", err)
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:      "att_mid_1",
		TaskID:         "tsk_mid_1",
		ProjectID:      "proj_mid",
		WBSessionID:    "ses_mid_1",
		LeaseToken:     "tok_mid_1",
		Adapter:        protocol.AdapterAgy,
		Isolation:      protocol.IsolationWorktree,
		RepoPath:       repoDir,
		MirrorBarePath: mirrorDir,
		BaseSHA:        baseSHA,
		Prompt:         "edit a then deliver then edit b",
	})
	if err := r.WaitAttemptDone(ctx, "att_mid_1"); err != nil {
		t.Fatalf("wait att_mid_1: %v", err)
	}

	_, items, err := r.outbox.ReadUnacked(ctx, "att_mid_1", 0, 100)
	if err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	deliveryCount := 0
	var lastDeliveryID string
	var finalState string
	for _, it := range items {
		if it.FrameType == protocol.OutboxFrameDeliveryPublished {
			deliveryCount++
			if id, ok := it.Payload["deliveryId"].(string); ok {
				lastDeliveryID = id
			}
		}
		if it.FrameType == protocol.OutboxFrameState {
			if st, ok := it.Payload["state"].(string); ok {
				finalState = st
			}
		}
	}
	if deliveryCount != 2 {
		t.Fatalf("expected 2 deliveries (1 mid-turn + 1 auto-wrapup for post-deliver edits), got %d", deliveryCount)
	}
	if finalState != string(protocol.AttemptSucceeded) {
		t.Fatalf("expected final state succeeded, got %q", finalState)
	}
	// Verify the second delivery ref actually contains b.txt in the bare mirror
	lsTree, err := exec.CommandContext(ctx, "git", "--git-dir", mirrorDir, "ls-tree", "-r", "--name-only", "refs/orbit/deliveries/"+lastDeliveryID).CombinedOutput()
	if err != nil {
		t.Fatalf("ls-tree latest delivery: %v (%s)", err, string(lsTree))
	}
	if !strings.Contains(string(lsTree), "b.txt") {
		t.Fatalf("expected auto-wrapup delivery %s to contain b.txt, got:\n%s", lastDeliveryID, string(lsTree))
	}

	// Scenario B: Corrupting the worktree (.git deleted) MUST cause worktreeHasChanges error and FAIL the attempt (never report clean success!).
	drv.onPrompt = func(_ context.Context, _ acp.SessionId, wt, _ string) (acp.PromptResponse, error) {
		_ = os.Remove(filepath.Join(wt, ".git"))
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:      "att_broken_wt",
		TaskID:         "tsk_broken_wt",
		ProjectID:      "proj_mid",
		WBSessionID:    "ses_broken_wt",
		LeaseToken:     "tok_broken_wt",
		Adapter:        protocol.AdapterAgy,
		Isolation:      protocol.IsolationWorktree,
		RepoPath:       repoDir,
		MirrorBarePath: mirrorDir,
		BaseSHA:        baseSHA,
		Prompt:         "corrupt git metadata",
	})
	if err := r.WaitAttemptDone(ctx, "att_broken_wt"); err != nil {
		t.Fatalf("wait att_broken_wt: %v", err)
	}
	_, brokenItems, err := r.outbox.ReadUnacked(ctx, "att_broken_wt", 0, 100)
	if err != nil {
		t.Fatalf("read broken outbox: %v", err)
	}
	var brokenState, brokenErrCode string
	for _, it := range brokenItems {
		if it.FrameType == protocol.OutboxFrameState {
			if st, ok := it.Payload["state"].(string); ok {
				brokenState = st
			}
			if ec, ok := it.Payload["errorCode"].(string); ok {
				brokenErrCode = ec
			}
		}
	}
	if brokenState != string(protocol.AttemptFailed) || brokenErrCode != "WORKTREE_CHECK_FAILED" {
		t.Fatalf("expected failed/WORKTREE_CHECK_FAILED when git status fails, got state=%q code=%q", brokenState, brokenErrCode)
	}
}

func TestAutoDeliverWorktree_TransientNetworkFailureRetainedForRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repoDir, _, baseSHA := initTestGitRepoAndMirror(t)
	dataDir := t.TempDir()

	var putAttempts atomic.Int32
	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/mirror-heads") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"heads":[]}`))
			return
		}
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/bundle") {
			n := putAttempts.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`temporary outage`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer fakeHub.Close()

	drv := &stubAdapterDriver{}
	drv.onPrompt = func(_ context.Context, _ acp.SessionId, wt, _ string) (acp.PromptResponse, error) {
		if err := os.WriteFile(filepath.Join(wt, "transient.txt"), []byte("retry me\n"), 0o644); err != nil {
			t.Errorf("write transient.txt: %v", err)
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	r, err := New(ctx, Config{
		MachineID:             "remote-node",
		HubHTTPURL:            fakeHub.URL,
		DataDir:               dataDir,
		SocketPath:            "none",
		Driver:                drv,
		DeliveryRetryInterval: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:      "att_transient_1",
		TaskID:         "tsk_transient_1",
		ProjectID:      "proj_remote",
		WBSessionID:    "ses_transient_1",
		LeaseToken:     "tok_transient_1",
		Adapter:        protocol.AdapterAgy,
		Isolation:      protocol.IsolationWorktree,
		RepoPath:       repoDir,
		MirrorBarePath: "orbit-hub://proj_remote",
		BaseSHA:        baseSHA,
		Prompt:         "edit file on remote",
	})

	waitCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if err := r.WaitAttemptDone(waitCtx, "att_transient_1"); err != nil {
		t.Fatalf("wait att_transient_1: %v", err)
	}

	if got := putAttempts.Load(); got < 2 {
		t.Fatalf("expected at least 2 bundle upload attempts (503 then 200), got %d", got)
	}

	_, items, err := r.outbox.ReadUnacked(ctx, "att_transient_1", 0, 100)
	if err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	sawDelivery := false
	finalState := ""
	for _, it := range items {
		if it.FrameType == protocol.OutboxFrameDeliveryPublished {
			sawDelivery = true
		}
		if it.FrameType == protocol.OutboxFrameState {
			if st, ok := it.Payload["state"].(string); ok {
				finalState = st
			}
		}
	}
	if !sawDelivery || finalState != string(protocol.AttemptSucceeded) {
		t.Fatalf("expected delivery_published + succeeded after transient retry, got sawDelivery=%v finalState=%q", sawDelivery, finalState)
	}
}

func TestWorktreeAutoDeliver_ShowUntrackedFilesNoAndImmutableHeadTree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	mirrorDir := filepath.Join(tmp, "mirror.git")
	dataDir := filepath.Join(tmp, "data")

	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit(repoDir, "init", "-b", "main")
	runGit(repoDir, "config", "user.email", "tester@example.com")
	runGit(repoDir, "config", "user.name", "Orbit Tester")
	// Explicitly hide untracked files in git status config!
	runGit(repoDir, "config", "status.showUntrackedFiles", "no")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repoDir, "add", ".")
	runGit(repoDir, "commit", "-m", "initial")
	baseSHA := runGit(repoDir, "rev-parse", "HEAD")

	if err := gitops.EnsureBareMirror(ctx, mirrorDir); err != nil {
		t.Fatalf("ensure bare mirror: %v", err)
	}

	drv := &stubAdapterDriver{}
	var capturedWT string
	drv.onPrompt = func(_ context.Context, _ acp.SessionId, wt, _ string) (acp.PromptResponse, error) {
		capturedWT = wt
		// Create ONLY a brand-new untracked file while status.showUntrackedFiles=no is configured
		if err := os.WriteFile(filepath.Join(wt, "untracked_only.txt"), []byte("new untracked content\n"), 0o644); err != nil {
			t.Errorf("write untracked_only.txt: %v", err)
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	r, err := New(ctx, Config{
		MachineID:  "test-node",
		DataDir:    dataDir,
		SocketPath: "none",
		Driver:     drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:      "att_untracked_no",
		TaskID:         "tsk_untracked_no",
		ProjectID:      "proj_untracked",
		WBSessionID:    "ses_untracked_no",
		LeaseToken:     "tok_untracked_no",
		Adapter:        protocol.AdapterAgy,
		Isolation:      protocol.IsolationWorktree,
		RepoPath:       repoDir,
		MirrorBarePath: mirrorDir,
		BaseSHA:        baseSHA,
		Prompt:         "add untracked file",
	})
	if err := r.WaitAttemptDone(ctx, "att_untracked_no"); err != nil {
		t.Fatalf("wait att_untracked_no: %v", err)
	}

	_, items, err := r.outbox.ReadUnacked(ctx, "att_untracked_no", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var headSHA string
	for _, it := range items {
		if it.FrameType == protocol.OutboxFrameDeliveryPublished {
			headSHA, _ = it.Payload["headSha"].(string)
		}
	}
	if headSHA == "" {
		t.Fatalf("expected auto-delivery of untracked file even with status.showUntrackedFiles=no")
	}
	// Verify immutable commitTreeHash matches current worktree before extra edit, and differs after extra edit
	pkgTree, err := commitTreeHash(ctx, capturedWT, headSHA)
	if err != nil || pkgTree == "" {
		t.Fatalf("commitTreeHash failed: tree=%q err=%v", pkgTree, err)
	}
	curTree1, err := worktreeTreeHash(ctx, capturedWT)
	if err != nil || curTree1 != pkgTree {
		t.Fatalf("expected worktreeTreeHash == commitTreeHash(headSHA): cur=%q pkg=%q err=%v", curTree1, pkgTree, err)
	}
	if err := os.WriteFile(filepath.Join(capturedWT, "after_pkg.txt"), []byte("extra\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	curTree2, err := worktreeTreeHash(ctx, capturedWT)
	if err != nil || curTree2 == pkgTree {
		t.Fatalf("expected worktreeTreeHash to diverge from immutable headSHA^{tree} after post-package edit")
	}
}

func TestRetryPendingDelivery_PermanentBlobErrorFailsAndReleasesSlot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")

	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && strings.HasPrefix(r.URL.Path, "/api/blobs/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/blobs/") {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte(`attachment too large`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer fakeHub.Close()

	r, err := New(ctx, Config{
		MachineID:             "remote-node",
		HubHTTPURL:            fakeHub.URL,
		DataDir:               dataDir,
		SocketPath:            "none",
		Driver:                &stubAdapterDriver{},
		DeliveryRetryInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	blobPath := filepath.Join(tmp, "blob.bin")
	if err := os.WriteFile(blobPath, []byte("123456"), 0o600); err != nil {
		t.Fatal(err)
	}
	attCtx, attCancel := context.WithCancel(ctx)
	att := &attemptContext{
		dispatch: protocol.AttemptDispatchFrame{
			AttemptID:  "att_perm_blob",
			TaskID:     "tsk_perm_blob",
			ProjectID:  "proj_blob",
			LeaseToken: "tok_perm_blob",
		},
		cancelFn:       attCancel,
		doneCh:         make(chan struct{}),
		promptDoneCh:   make(chan struct{}),
		promptReturned: true,
		tracker:        NewActiveSwarmTracker("att_perm_blob"),
	}
	r.mu.Lock()
	r.attempts[att.dispatch.AttemptID] = att
	r.mu.Unlock()

	if err := r.outbox.SavePendingDelivery(ctx, PendingDelivery{
		DeliveryID:     "dlv_blob_413",
		AttemptID:      att.dispatch.AttemptID,
		LeaseToken:     att.dispatch.LeaseToken,
		TaskID:         att.dispatch.TaskID,
		ProjectID:      att.dispatch.ProjectID,
		RepoRoot:       tmp,
		MirrorBarePath: "orbit-hub://proj_blob",
		ReviewBaseSHA:  "abc",
		HeadSHA:        "def",
		Summary:        "blob fail",
		IsFinal:        true,
		StagedBlobs: []gitops.PackagedBlob{
			{Item: protocol.BlobManifestItem{SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Size: 6}, LocalPath: blobPath},
		},
	}); err != nil {
		t.Fatal(err)
	}

	r.retryPendingDeliveries(ctx)

	select {
	case <-attCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatalf("expected permanent 413 blob error to finalize and release waiting attempt slot")
	}

	// Pending delivery must be marked emitted so it never retries forever
	rem, err := r.outbox.ListUnemittedDeliveries(ctx)
	if err != nil || len(rem) != 0 {
		t.Fatalf("expected 0 unemitted deliveries after permanent blob rejection, got %d err=%v", len(rem), err)
	}
	_, items, _ := r.outbox.ReadUnacked(ctx, att.dispatch.AttemptID, 0, 20)
	sawFailed := false
	for _, it := range items {
		if it.FrameType == protocol.OutboxFrameState && it.Payload["state"] == string(protocol.AttemptFailed) && it.Payload["errorCode"] == "DELIVERY_BLOB_REJECTED" {
			sawFailed = true
		}
	}
	if !sawFailed {
		t.Fatalf("expected DELIVERY_BLOB_REJECTED failed state in outbox, got %+v", items)
	}
}

func TestAutoDeliverTransientError_NeedsVerificationWaitsForDelivery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit(repoDir, "init", "-b", "main")
	runGit(repoDir, "config", "user.email", "tester@example.com")
	runGit(repoDir, "config", "user.name", "Orbit Tester")
	if err := os.WriteFile(filepath.Join(repoDir, "main.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repoDir, "add", ".")
	runGit(repoDir, "commit", "-m", "init")
	baseSHA := runGit(repoDir, "rev-parse", "HEAD")

	var puts atomic.Int32
	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/mirror-heads") {
			_, _ = w.Write([]byte(`{"heads":[]}`))
			return
		}
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/bundle") {
			if puts.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer fakeHub.Close()

	var r *Runner
	drv := &stubAdapterDriver{}
	drv.onPrompt = func(_ context.Context, sid acp.SessionId, wt, _ string) (acp.PromptResponse, error) {
		// Record an unresolved rejected tool permission AND edit worktree
		r.mu.Lock()
		att := r.attempts["att_nv_retry"]
		r.mu.Unlock()
		if att != nil {
			att.tracker.RecordToolRejection()
		}
		_ = os.WriteFile(filepath.Join(wt, "main.txt"), []byte("v2 with rejected tool\n"), 0o644)
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	var err error
	r, err = New(ctx, Config{
		MachineID:             "remote-node",
		HubHTTPURL:            fakeHub.URL,
		DataDir:               dataDir,
		SocketPath:            "none",
		Driver:                drv,
		DeliveryRetryInterval: 80 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:      "att_nv_retry",
		TaskID:         "tsk_nv_retry",
		ProjectID:      "proj_nv",
		WBSessionID:    "ses_nv_retry",
		LeaseToken:     "tok_nv_retry",
		Adapter:        protocol.AdapterAgy,
		Isolation:      protocol.IsolationWorktree,
		RepoPath:       repoDir,
		MirrorBarePath: "orbit-hub://proj_nv",
		BaseSHA:        baseSHA,
		Prompt:         "edit with failing tool",
	})
	waitCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if err := r.WaitAttemptDone(waitCtx, "att_nv_retry"); err != nil {
		t.Fatalf("wait att_nv_retry: %v", err)
	}

	_, items, _ := r.outbox.ReadUnacked(ctx, "att_nv_retry", 0, 100)
	dlvSeq := int64(0)
	nvSeq := int64(0)
	for _, it := range items {
		if it.FrameType == protocol.OutboxFrameDeliveryPublished {
			dlvSeq = it.OutboxSeq
		}
		if it.FrameType == protocol.OutboxFrameState && it.Payload["state"] == string(protocol.AttemptNeedsVerification) {
			nvSeq = it.OutboxSeq
		}
	}
	if dlvSeq == 0 || nvSeq == 0 || dlvSeq >= nvSeq {
		t.Fatalf("expected delivery_published strictly BEFORE needs_verification, got dlvSeq=%d nvSeq=%d", dlvSeq, nvSeq)
	}
}

func TestWorktreeAutoDeliver_MidDeliverThenRevertToBasePublishesFinalSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	mirrorDir := filepath.Join(tmp, "mirror.git")
	dataDir := filepath.Join(tmp, "data")

	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit(repoDir, "init", "-b", "main")
	runGit(repoDir, "config", "user.email", "tester@example.com")
	runGit(repoDir, "config", "user.name", "Orbit Tester")
	if err := os.WriteFile(filepath.Join(repoDir, "base.txt"), []byte("clean\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repoDir, "add", ".")
	runGit(repoDir, "commit", "-m", "initial")
	baseSHA := runGit(repoDir, "rev-parse", "HEAD")

	if err := gitops.EnsureBareMirror(ctx, mirrorDir); err != nil {
		t.Fatal(err)
	}

	drv := &stubAdapterDriver{}
	var r *Runner
	drv.onPrompt = func(pctx context.Context, _ acp.SessionId, wt, _ string) (acp.PromptResponse, error) {
		tempFile := filepath.Join(wt, "temporary_scratch.txt")
		if err := os.WriteFile(tempFile, []byte("mid turn content\n"), 0o644); err != nil {
			t.Errorf("write tempFile: %v", err)
		}
		if _, err := r.HandleLocalDeliver(pctx, LocalDeliverRequest{
			AttemptID: "att_revert_base",
			Summary:   "mid delivery with temp file",
		}); err != nil {
			t.Errorf("mid HandleLocalDeliver: %v", err)
		}
		// Now delete the temporary file so the worktree reverts back to baseSHA!
		if err := os.Remove(tempFile); err != nil {
			t.Errorf("remove tempFile: %v", err)
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	var err error
	r, err = New(ctx, Config{
		MachineID:  "test-node",
		DataDir:    dataDir,
		SocketPath: "none",
		Driver:     drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:      "att_revert_base",
		TaskID:         "tsk_revert_base",
		ProjectID:      "proj_revert",
		WBSessionID:    "ses_revert_base",
		LeaseToken:     "tok_revert_base",
		Adapter:        protocol.AdapterAgy,
		Isolation:      protocol.IsolationWorktree,
		RepoPath:       repoDir,
		MirrorBarePath: mirrorDir,
		BaseSHA:        baseSHA,
		Prompt:         "add file, deliver, then remove it back to base",
	})
	if err := r.WaitAttemptDone(ctx, "att_revert_base"); err != nil {
		t.Fatalf("wait att_revert_base: %v", err)
	}

	_, items, err := r.outbox.ReadUnacked(ctx, "att_revert_base", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var dlvs []map[string]any
	var finalDlvID string
	for _, it := range items {
		if it.FrameType == protocol.OutboxFrameDeliveryPublished {
			dlvs = append(dlvs, it.Payload)
		}
		if it.FrameType == protocol.OutboxFrameState && it.Payload["state"] == string(protocol.AttemptSucceeded) {
			finalDlvID, _ = it.Payload["deliveryId"].(string)
		}
	}
	if len(dlvs) != 2 {
		t.Fatalf("expected 2 deliveries (mid + final revert-to-base), got %d: %+v", len(dlvs), dlvs)
	}
	finalDlv := dlvs[1]
	if finalDlv["headSha"] != baseSHA {
		t.Fatalf("expected final revert delivery headSha == baseSHA (%s), got %v", baseSHA, finalDlv["headSha"])
	}
	if finalDlvID != finalDlv["deliveryId"] {
		t.Fatalf("expected succeeded state deliveryId=%v, got %q", finalDlv["deliveryId"], finalDlvID)
	}
	// Verify the git tree of the final delivery ref in bare mirror does NOT contain temporary_scratch.txt
	finalRef, _ := finalDlv["gitRef"].(string)
	treeFiles := runGit(mirrorDir, "ls-tree", "-r", "--name-only", finalRef)
	if strings.Contains(treeFiles, "temporary_scratch.txt") {
		t.Fatalf("final delivery ref %s still contains deleted temporary_scratch.txt:\n%s", finalRef, treeFiles)
	}
}
