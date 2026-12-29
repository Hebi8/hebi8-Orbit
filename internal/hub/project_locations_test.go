package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func initTestGitRepo(t *testing.T, dir, originURL string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmds := [][]string{
		{"git", "init"},
		{"git", "config", "user.email", "user@example.com"},
		{"git", "config", "user.name", "Orbit Test"},
	}
	if strings.TrimSpace(originURL) != "" {
		cmds = append(cmds, []string{"git", "remote", "add", "origin", originURL})
	}
	for _, args := range cmds {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v\n%s", args, err, string(out))
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"git", "add", "."}, {"git", "commit", "-m", "init"}} {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v\n%s", args, err, string(out))
		}
	}
}

func TestPatchLocationRepoIdentitySyncAndConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	workRoot := filepath.Join(tmp, "work")
	repoA := filepath.Join(workRoot, "repo-a")
	repoB := filepath.Join(workRoot, "repo-b")
	plainDir := filepath.Join(workRoot, "plain-folder")
	initTestGitRepo(t, repoA, "https://github.com/example/repo-a.git")
	initTestGitRepo(t, repoB, "https://github.com/example/repo-b.git")
	if err := os.MkdirAll(plainDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(`schemaVersion: 1
machines:
  hub-node:
    displayName: "Hub Node"
    transport: "local_ws"
    capabilities: ["primary-dev"]
  mac-node:
    displayName: "Mac Node"
    transport: "local_ws"
    capabilities: ["primary-dev"]
`), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "hub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		Store: st,
		HubConfig: protocol.HubConfig{
			ListenAddr: "127.0.0.1:0",
			DataDir:    dataDir,
			ConfigDir:  cfgDir,
			DevToken:   "test-dev-token",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()

	if _, err := st.UpdateMachineMetadata(ctx, "hub-node", protocol.UpdateMachineRequest{
		AllowedRoots: []string{workRoot},
	}, "human"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateMachineMetadata(ctx, "mac-node", protocol.UpdateMachineRequest{
		AllowedRoots: []string{workRoot},
	}, "human"); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	doReq := func(method, path string, body any) (*http.Response, []byte) {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, _ := http.NewRequest(method, ts.URL+path, &buf)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Orbit-Dev-Token", "test-dev-token")
		req.Header.Set("X-Orbit-Request", "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp, out.Bytes()
	}

	// Create project bound to repoA (single location)
	resp, raw := doReq(http.MethodPost, "/api/projects", protocol.CreateProjectRequest{
		MachineID:   "hub-node",
		RepoPath:    repoA,
		DisplayName: "Repo Sync Proj",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create project failed (%d): %s", resp.StatusCode, string(raw))
	}
	var created protocol.CreateProjectResponse
	_ = json.Unmarshal(raw, &created)
	projID := created.Project.ProjectID
	partID := created.Project.Parts[0].PartID
	loc1ID := created.Project.Parts[0].Locations[0].LocationID
	if !strings.Contains(created.Project.Parts[0].RepoIdentity, "repo-a") {
		t.Fatalf("expected initial repo_identity containing repo-a, got %q", created.Project.Parts[0].RepoIdentity)
	}

	// 1. Single-location part: PATCH absPath -> repoB MUST sync part.repo_identity to repo-b
	resp, raw = doReq(http.MethodPatch, "/api/projects/"+projID+"/parts/"+partID+"/locations/"+loc1ID, protocol.UpdateProjectLocationRequest{
		AbsPath: &repoB,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH to repoB failed (%d): %s", resp.StatusCode, string(raw))
	}
	var patchRes struct {
		Project protocol.ProjectView `json:"project"`
	}
	_ = json.Unmarshal(raw, &patchRes)
	if !strings.Contains(patchRes.Project.Parts[0].RepoIdentity, "repo-b") {
		t.Fatalf("expected part.repo_identity synced to repo-b, got %q", patchRes.Project.Parts[0].RepoIdentity)
	}

	// 2. Single-location part: PATCH absPath -> plainDir MUST clear part.repo_identity
	resp, raw = doReq(http.MethodPatch, "/api/projects/"+projID+"/parts/"+partID+"/locations/"+loc1ID, protocol.UpdateProjectLocationRequest{
		AbsPath: &plainDir,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH to plainDir failed (%d): %s", resp.StatusCode, string(raw))
	}
	patchRes = struct {
		Project protocol.ProjectView `json:"project"`
	}{}
	_ = json.Unmarshal(raw, &patchRes)
	if patchRes.Project.Parts[0].RepoIdentity != "" {
		t.Fatalf("expected part.repo_identity cleared for plain folder, got %q", patchRes.Project.Parts[0].RepoIdentity)
	}

	// Rebind back to repoA, add a second location (mac-node -> repoA), then PATCH loc2 -> repoB MUST return 409 ERR_REPO_IDENTITY_CONFLICT!
	resp, raw = doReq(http.MethodPatch, "/api/projects/"+projID+"/parts/"+partID+"/locations/"+loc1ID, protocol.UpdateProjectLocationRequest{
		AbsPath: &repoA,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH back to repoA failed (%d): %s", resp.StatusCode, string(raw))
	}
	_, loc2, _, err := st.CreateProjectLocation(ctx, projID, partID, protocol.CreateProjectLocationRequest{
		MachineID: "mac-node",
		AbsPath:   repoA,
		Isolation: protocol.IsolationWorktree,
	}, &protocol.LocationRuntimeState{Exists: true, IsGit: true}, "github.com/example/repo-a", "human")
	if err != nil {
		t.Fatal(err)
	}

	resp, raw = doReq(http.MethodPatch, "/api/projects/"+projID+"/parts/"+partID+"/locations/"+loc2.LocationID, protocol.UpdateProjectLocationRequest{
		AbsPath: &repoB,
	})
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(raw), "ERR_REPO_IDENTITY_CONFLICT") {
		t.Fatalf("expected 409 ERR_REPO_IDENTITY_CONFLICT for multi-location conflict, got %d: %s", resp.StatusCode, string(raw))
	}
}

func TestLocalPlaceholderRepoIdentitySmoothUpgradeAndGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	workRoot := filepath.Join(tmp, "work")
	localRefreshDir := filepath.Join(workRoot, "fresh-refresh")
	localDispatchDir := filepath.Join(workRoot, "fresh-dispatch")
	localConflictDir := filepath.Join(workRoot, "fresh-conflict")
	localOutboxDir := filepath.Join(workRoot, "fresh-outbox")
	establishedDir := filepath.Join(workRoot, "established-a")

	initTestGitRepo(t, localRefreshDir, "")
	initTestGitRepo(t, localDispatchDir, "")
	initTestGitRepo(t, localConflictDir, "")
	initTestGitRepo(t, localOutboxDir, "")
	initTestGitRepo(t, establishedDir, "https://github.com/example/repo-a.git")

	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
	}

	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(`schemaVersion: 1
machines:
  hub-node:
    displayName: "Hub Node"
    transport: "local_ws"
    capabilities: ["primary-dev"]
    adapters:
      agy: {}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "hub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		Store: st,
		HubConfig: protocol.HubConfig{
			ListenAddr: "127.0.0.1:0",
			DataDir:    dataDir,
			ConfigDir:  cfgDir,
			DevToken:   "test-dev-token",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()

	if _, err := st.UpdateMachineMetadata(ctx, "hub-node", protocol.UpdateMachineRequest{
		AllowedRoots: []string{workRoot},
	}, "human"); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	doReq := func(method, path string, body any) (*http.Response, []byte) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, _ := http.NewRequest(method, ts.URL+path, &buf)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Orbit-Dev-Token", "test-dev-token")
		req.Header.Set("X-Orbit-Request", "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp, out.Bytes()
	}

	registerProj := func(dir, name string) protocol.ProjectView {
		t.Helper()
		resp, raw := doReq(http.MethodPost, "/api/projects", protocol.CreateProjectRequest{
			MachineID:   "hub-node",
			RepoPath:    dir,
			DisplayName: name,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create project %s failed (%d): %s", name, resp.StatusCode, string(raw))
		}
		var cr protocol.CreateProjectResponse
		_ = json.Unmarshal(raw, &cr)
		return cr.Project
	}

	// 1. Register local Git repo without origin -> local:fresh-refresh, then add origin and refresh locations.
	pRefresh := registerProj(localRefreshDir, "Fresh Refresh")
	if pRefresh.RepoIdentity != "local:fresh-refresh" || pRefresh.Parts[0].RepoIdentity != "local:fresh-refresh" {
		t.Fatalf("expected local:fresh-refresh placeholder, got proj=%q part=%q", pRefresh.RepoIdentity, pRefresh.Parts[0].RepoIdentity)
	}
	runGit(localRefreshDir, "remote", "add", "origin", "https://github.com/example/newly-bound.git")

	resp, raw := doReq(http.MethodPost, "/api/projects/"+pRefresh.ProjectID+"/locations/refresh", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("locations/refresh failed (%d): %s", resp.StatusCode, string(raw))
	}
	var refResp struct {
		Project protocol.ProjectView `json:"project"`
	}
	_ = json.Unmarshal(raw, &refResp)
	if refResp.Project.RepoIdentity != "github.com/example/newly-bound" || refResp.Project.Parts[0].RepoIdentity != "github.com/example/newly-bound" {
		t.Fatalf("locations/refresh did not upgrade repoIdentity: proj=%q part=%q", refResp.Project.RepoIdentity, refResp.Project.Parts[0].RepoIdentity)
	}
	dynProjs, err := st.ListDynamicProjects(ctx)
	if err != nil || dynProjs[pRefresh.ProjectID].RepoIdentity != "github.com/example/newly-bound" {
		t.Fatalf("projects.config_json not synced after refresh upgrade: %+v err=%v", dynProjs[pRefresh.ProjectID], err)
	}

	// 2. Register second local Git repo without origin, add origin, and directly POST /api/projects/{id}/tasks.
	pDispatch := registerProj(localDispatchDir, "Fresh Dispatch")
	if pDispatch.RepoIdentity != "local:fresh-dispatch" {
		t.Fatalf("expected local:fresh-dispatch placeholder, got %q", pDispatch.RepoIdentity)
	}
	runGit(localDispatchDir, "remote", "add", "origin", "https://github.com/example/direct-dispatch.git")
	resp, raw = doReq(http.MethodPost, "/api/projects/"+pDispatch.ProjectID+"/tasks", protocol.CreateTaskRequest{
		Title:   "First task after remote add",
		Goal:    "Verify smooth dispatch upgrade",
		Adapter: protocol.AdapterAgy,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("direct POST /tasks after remote add failed (%d): %s", resp.StatusCode, string(raw))
	}
	reloadedDispatch, err := st.GetProject(ctx, pDispatch.ProjectID)
	if err != nil || reloadedDispatch.RepoIdentity != "github.com/example/direct-dispatch" || reloadedDispatch.Parts[0].RepoIdentity != "github.com/example/direct-dispatch" {
		t.Fatalf("pre-dispatch upgrade did not persist: proj=%+v err=%v", reloadedDispatch, err)
	}

	// 3. Third local Git repo binds origin colliding with already-registered pRefresh -> MUST refuse upgrade!
	pConflict := registerProj(localConflictDir, "Fresh Conflict")
	runGit(localConflictDir, "remote", "add", "origin", "https://github.com/example/newly-bound.git")
	resp, raw = doReq(http.MethodPost, "/api/projects/"+pConflict.ProjectID+"/locations/refresh", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("conflict locations/refresh unexpected status %d: %s", resp.StatusCode, string(raw))
	}
	if afterRef, err := st.GetProject(ctx, pConflict.ProjectID); err != nil || afterRef.RepoIdentity != "local:fresh-conflict" {
		t.Fatalf("conflicting locations/refresh must NOT overwrite placeholder, got %q err=%v", afterRef.RepoIdentity, err)
	}
	if _, _, _, uErr := st.UpgradeLocalProjectRepoIdentity(ctx, pConflict.ProjectID, pConflict.Parts[0].PartID, "github.com/example/newly-bound", "human"); !errors.Is(uErr, store.ErrRepoIdentityConflict) {
		t.Fatalf("expected ErrRepoIdentityConflict for cross-project collision, got %v", uErr)
	}
	resp, raw = doReq(http.MethodPost, "/api/projects/"+pConflict.ProjectID+"/tasks", protocol.CreateTaskRequest{
		Title:   "Conflicting remote task",
		Goal:    "Should be blocked",
		Adapter: protocol.AdapterAgy,
	})
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(raw), "ERR_REPO_IDENTITY_MISMATCH") {
		t.Fatalf("expected 409 ERR_REPO_IDENTITY_MISMATCH on conflicting origin dispatch, got %d: %s", resp.StatusCode, string(raw))
	}

	// 4. Established non-local:* project (repo-a) whose local dir origin mutates to repo-b MUST refuse upgrade and fail worktree prep!
	pEst := registerProj(establishedDir, "Established A")
	if pEst.RepoIdentity != "github.com/example/repo-a" {
		t.Fatalf("expected github.com/example/repo-a, got %q", pEst.RepoIdentity)
	}
	runGit(establishedDir, "remote", "set-url", "origin", "https://github.com/example/repo-b.git")
	resp, raw = doReq(http.MethodPost, "/api/projects/"+pEst.ProjectID+"/locations/refresh", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("established refresh failed (%d): %s", resp.StatusCode, string(raw))
	}
	if afterEst, err := st.GetProject(ctx, pEst.ProjectID); err != nil || afterEst.RepoIdentity != "github.com/example/repo-a" || afterEst.Parts[0].RepoIdentity != "github.com/example/repo-a" {
		t.Fatalf("established repoIdentity must never be overwritten on refresh: %+v err=%v", afterEst, err)
	}
	if _, _, _, uErr := st.UpgradeLocalProjectRepoIdentity(ctx, pEst.ProjectID, pEst.Parts[0].PartID, "github.com/example/repo-b", "human"); !errors.Is(uErr, store.ErrRepoIdentityConflict) {
		t.Fatalf("expected ErrRepoIdentityConflict on established project mutation, got %v", uErr)
	}
	if _, _, wtErr := runner.PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		ProjectID:    pEst.ProjectID,
		TaskID:       "tsk_est_mismatch",
		AttemptID:    "att_est_mismatch",
		RepoPath:     establishedDir,
		RepoIdentity: pEst.RepoIdentity,
	}, tmp); wtErr == nil || !strings.Contains(wtErr.Error(), "ERR_REPO_IDENTITY_MISMATCH") {
		t.Fatalf("expected strict ERR_REPO_IDENTITY_MISMATCH for established project with mutated origin, got %v", wtErr)
	}

	// 5. Outbox observedRepoIdentity upgrades local:* project inside IngestOutboxBatch, and SyncRegistry preserves upgraded identity across restart.
	pOutbox := registerProj(localOutboxDir, "Fresh Outbox")
	createdOutbox, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     pOutbox.ProjectID,
		Title:         "Outbox Upgrade Task",
		Goal:          "Observe remote mid-turn",
		MachineID:     "hub-node",
		PartID:        pOutbox.Parts[0].PartID,
		LocationID:    pOutbox.Parts[0].Locations[0].LocationID,
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatalf("create outbox task: %v", err)
	}
	ingRes, err := st.IngestOutboxBatch(ctx, "hub-node", "run-ob", protocol.AttemptOutboxBatchFrame{
		AttemptID:  createdOutbox.Attempt.AttemptID,
		LeaseToken: createdOutbox.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "evt_obs_upgrade",
			FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{
				"state":                string(protocol.AttemptRunning),
				"observedRepoIdentity": "github.com/example/outbox-upgraded",
			},
			TS: time.Now().UnixMilli(),
		}},
	})
	if err != nil || !ingRes.ProjectRegistryChanged {
		t.Fatalf("expected IngestOutboxBatch ProjectRegistryChanged=true, got %+v err=%v", ingRes, err)
	}
	if afterOB, err := st.GetProject(ctx, pOutbox.ProjectID); err != nil || afterOB.RepoIdentity != "github.com/example/outbox-upgraded" {
		t.Fatalf("expected outbox upgraded repoIdentity, got %q err=%v", afterOB.RepoIdentity, err)
	}
	if err := st.SyncRegistry(ctx, dataDir, protocol.ProjectsConfig{
		SchemaVersion: 1,
		Projects: map[string]protocol.ProjectConfig{
			pOutbox.ProjectID: {
				DisplayName:  "Fresh Outbox",
				RepoIdentity: "local:fresh-outbox",
			},
		},
	}, protocol.MachinesConfig{SchemaVersion: 1}); err != nil {
		t.Fatalf("SyncRegistry: %v", err)
	}
	if afterSync, err := st.GetProject(ctx, pOutbox.ProjectID); err != nil || afterSync.RepoIdentity != "github.com/example/outbox-upgraded" {
		t.Fatalf("SyncRegistry must preserve upgraded remote identity over yaml local:* placeholder, got %q err=%v", afterSync.RepoIdentity, err)
	}

	// 6. Multi-Git-Part project: upgrading Part B (local:part-b) via outbox MUST record deliveries.repo_identity
	//    as Part B's upgraded identity (both in the upgrading batch and subsequent batches), never Part A's!
	partBDir := filepath.Join(workRoot, "part-b-local")
	initTestGitRepo(t, partBDir, "")
	pMulti, partB, _, err := st.CreateProjectPart(
		ctx, pRefresh.ProjectID, "Part B", protocol.ProjectPartGit, "local:part-b-local",
		"hub-node", partBDir, &protocol.LocationRuntimeState{Exists: true, IsGit: true}, "human",
	)
	if err != nil {
		t.Fatalf("CreateProjectPart Part B: %v", err)
	}
	if pMulti.RepoIdentity != "github.com/example/newly-bound" {
		t.Fatalf("expected project identity to stay Part A's identity, got %q", pMulti.RepoIdentity)
	}
	multiTask, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     pRefresh.ProjectID,
		Title:         "Multi Part B Task",
		Goal:          "Publish delivery on Part B",
		MachineID:     "hub-node",
		PartID:        partB.PartID,
		LocationID:    partB.Locations[0].LocationID,
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatalf("create multi-part task: %v", err)
	}
	pkg1, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir: partBDir, DeliveryID: "dlv_partb_1", TaskID: multiTask.Task.TaskID, AttemptID: multiTask.Attempt.AttemptID,
	})
	if err != nil {
		t.Fatalf("PackageCheckpoint dlv_partb_1: %v", err)
	}
	if err := gitops.PushDeliveryRef(ctx, pkg1.RepoRoot, pRefresh.MirrorBarePath, "dlv_partb_1", pkg1.HeadSHA); err != nil {
		t.Fatalf("PushDeliveryRef dlv_partb_1: %v", err)
	}
	ingPartB1, err := st.IngestOutboxBatch(ctx, "hub-node", "run-mb", protocol.AttemptOutboxBatchFrame{
		AttemptID:  multiTask.Attempt.AttemptID,
		LeaseToken: multiTask.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "evt_partb_dlv1",
			FrameType: protocol.OutboxFrameDeliveryPublished,
			Payload: map[string]any{
				"deliveryId":           "dlv_partb_1",
				"baseSha":              pkg1.ReviewBaseSHA,
				"headSha":              pkg1.HeadSHA,
				"gitRef":               "refs/orbit/deliveries/dlv_partb_1",
				"summary":              "Part B delivery 1",
				"manifest":             pkg1.Manifest,
				"observedRepoIdentity": "github.com/example/part-b-upgraded",
			},
			TS: time.Now().UnixMilli(),
		}},
	})
	if err != nil || !ingPartB1.ProjectRegistryChanged {
		t.Fatalf("IngestOutboxBatch Part B dlv1 failed: res=%+v err=%v", ingPartB1, err)
	}
	dlv1, _, _, _, err := st.GetDeliveryDetail(ctx, "dlv_partb_1")
	if err != nil || dlv1.RepoIdentity != "github.com/example/part-b-upgraded" {
		t.Fatalf("expected dlv_partb_1 repoIdentity=github.com/example/part-b-upgraded, got %q err=%v", dlv1.RepoIdentity, err)
	}
	// Subsequent batch on Part B (without observedRepoIdentity) MUST also record Part B's identity, not Part A's!
	pkg2, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir: partBDir, DeliveryID: "dlv_partb_2", TaskID: multiTask.Task.TaskID, AttemptID: multiTask.Attempt.AttemptID,
	})
	if err != nil {
		t.Fatalf("PackageCheckpoint dlv_partb_2: %v", err)
	}
	if err := gitops.PushDeliveryRef(ctx, pkg2.RepoRoot, pRefresh.MirrorBarePath, "dlv_partb_2", pkg2.HeadSHA); err != nil {
		t.Fatalf("PushDeliveryRef dlv_partb_2: %v", err)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "run-mb", protocol.AttemptOutboxBatchFrame{
		AttemptID:  multiTask.Attempt.AttemptID,
		LeaseToken: multiTask.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2,
			EventID:   "evt_partb_dlv2",
			FrameType: protocol.OutboxFrameDeliveryPublished,
			Payload: map[string]any{
				"deliveryId": "dlv_partb_2",
				"baseSha":    pkg2.ReviewBaseSHA,
				"headSha":    pkg2.HeadSHA,
				"gitRef":     "refs/orbit/deliveries/dlv_partb_2",
				"summary":    "Part B delivery 2",
				"manifest":   pkg2.Manifest,
			},
			TS: time.Now().UnixMilli(),
		}},
	}); err != nil {
		t.Fatalf("IngestOutboxBatch Part B dlv2 failed: %v", err)
	}
	dlv2, _, _, _, err := st.GetDeliveryDetail(ctx, "dlv_partb_2")
	if err != nil || dlv2.RepoIdentity != "github.com/example/part-b-upgraded" {
		t.Fatalf("expected subsequent dlv_partb_2 repoIdentity=github.com/example/part-b-upgraded, got %q err=%v", dlv2.RepoIdentity, err)
	}
	if afterMulti, err := st.GetProject(ctx, pRefresh.ProjectID); err != nil || afterMulti.RepoIdentity != "github.com/example/newly-bound" {
		t.Fatalf("upgrading Part B must preserve Part A project-level identity, got %q err=%v", afterMulti.RepoIdentity, err)
	}

	// 7. Remote WS Runner reconnect & outbox AutoConsumeQueue MUST serve inspect_dir RPC without deadlocking the read loop!
	devHdrs := map[string]string{"X-Orbit-Dev-Token": "test-dev-token", "X-Orbit-Request": "1"}
	remoteID, remoteTok := pairTestRunner(t, ts, devHdrs, "remote-mac")
	remoteMirror := filepath.Join(dataDir, "git", "remote-proj.git")
	if err := gitops.EnsureBareMirror(ctx, remoteMirror); err != nil {
		t.Fatalf("EnsureBareMirror remote: %v", err)
	}
	pRemoteConflict, _, err := st.CreateDynamicProject(ctx, "remote-conflict", protocol.ProjectConfig{
		DisplayName:       "Remote Conflict",
		RepoIdentity:      "local:remote-conflict",
		DefaultBranch:     "main",
		DefaultCapability: "primary-dev",
		DefaultAdapter:    protocol.AdapterAgy,
		Anchors: map[string]protocol.ProjectAnchorConfig{
			"primary-dev": {Machine: remoteID, RepoPath: "/home/orbit/remote-conflict"},
		},
	}, remoteMirror, "human")
	if err != nil {
		t.Fatalf("CreateDynamicProject remote-conflict: %v", err)
	}
	pRemoteQueue, _, err := st.CreateDynamicProject(ctx, "remote-queue", protocol.ProjectConfig{
		DisplayName:       "Remote Queue",
		RepoIdentity:      "local:remote-queue",
		DefaultBranch:     "main",
		DefaultCapability: "primary-dev",
		DefaultAdapter:    protocol.AdapterAgy,
		Anchors: map[string]protocol.ProjectAnchorConfig{
			"primary-dev": {Machine: remoteID, RepoPath: "/home/orbit/remote-queue"},
		},
	}, remoteMirror, "human")
	if err != nil {
		t.Fatalf("CreateDynamicProject remote-queue: %v", err)
	}
	// Seed a leased attempt on pRemoteConflict BEFORE the remote runner connects (exercises post-hello dispatchPendingLeasedForMachine).
	queuedConflictTask, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     pRemoteConflict.ProjectID,
		Title:         "Remote Reconnect Conflict",
		Goal:          "Must fail conflict via inspect_dir RPC on reconnect",
		MachineID:     remoteID,
		PartID:        pRemoteConflict.Parts[0].PartID,
		LocationID:    pRemoteConflict.Parts[0].Locations[0].LocationID,
		Adapter:       protocol.AdapterAgy,
		Anchor:        &protocol.ProjectAnchorConfig{Machine: remoteID, RepoPath: "/home/orbit/remote-conflict"},
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatalf("create remote conflict task: %v", err)
	}

	var rpcMu sync.Mutex
	inspectIdentities := map[string]string{
		"/home/orbit/remote-conflict": "github.com/example/newly-bound", // collides with pRefresh!
		"/home/orbit/remote-queue":    "local:remote-queue",
	}
	dispatchedCh := make(chan protocol.AttemptDispatchFrame, 8)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	wsCtx, wsCancel := context.WithCancel(ctx)
	defer wsCancel()
	conn, _, err := websocket.Dial(wsCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"X-Orbit-Machine-Id": []string{remoteID},
			"Authorization":      []string{"Bearer " + remoteTok},
		},
	})
	if err != nil {
		t.Fatalf("dial remote /ws/runner: %v", err)
	}
	defer conn.CloseNow()

	var writeMu sync.Mutex
	writeWS := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.Write(wsCtx, websocket.MessageText, b)
	}
	writeWS(protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        remoteID,
		RunnerInstanceID: "run_remote_1",
		RunnerVersion:    "0.3.22",
		Capabilities:     []string{protocol.RunnerCapFSPlainV1, protocol.RunnerCapBundleV1},
		Adapters:         []protocol.Adapter{protocol.AdapterAgy},
	})
	go func() {
		for {
			_, rawMsg, rErr := conn.Read(wsCtx)
			if rErr != nil {
				return
			}
			var hdr protocol.RunnerFrameHeader
			if json.Unmarshal(rawMsg, &hdr) != nil {
				continue
			}
			switch hdr.Type {
			case protocol.RunnerMsgRPC:
				var req protocol.RunnerRPCFrame
				_ = json.Unmarshal(rawMsg, &req)
				pathArg, _ := req.Args["path"].(string)
				rpcMu.Lock()
				rid := inspectIdentities[pathArg]
				rpcMu.Unlock()
				writeWS(protocol.RunnerRPCResultFrame{
					Type:      protocol.RunnerMsgRPCResult,
					RequestID: req.RequestID,
					OK:        true,
					Data: map[string]any{
						"valid": true, "exists": true, "isGit": true,
						"repoRoot": pathArg, "repoIdentity": rid, "defaultBranch": "main",
					},
				})
			case protocol.RunnerMsgAttemptDispatch:
				var df protocol.AttemptDispatchFrame
				if json.Unmarshal(rawMsg, &df) == nil {
					dispatchedCh <- df
				}
			}
		}
	}()

	// (a) Reconnect dispatch MUST inspect remote repo via RPC without 15s deadlock and fail with ERR_REPO_IDENTITY_MISMATCH!
	deadline := time.Now().Add(4 * time.Second)
	for {
		att, aErr := st.GetAttemptRecord(ctx, queuedConflictTask.Attempt.AttemptID)
		if aErr == nil && att.State == protocol.AttemptFailed && att.ErrorCode == "ERR_REPO_IDENTITY_MISMATCH" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("remote reconnect conflict check timed out or bypassed; att=%+v err=%v", att, aErr)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// (b) Outbox AutoConsumeQueue on remote runner MUST inspect remote repo off the WS read loop and upgrade before Turn 2!
	resp, raw = doReq(http.MethodPost, "/api/projects/"+pRemoteQueue.ProjectID+"/tasks", protocol.CreateTaskRequest{
		Title: "Remote Queue Upgrade", Goal: "Turn 1", Adapter: protocol.AdapterAgy,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create remote-queue task (%d): %s", resp.StatusCode, string(raw))
	}
	var rqResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &rqResp)
	var df1 protocol.AttemptDispatchFrame
	select {
	case df1 = <-dispatchedCh:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for remote Turn 1 dispatch")
	}
	writeWS(protocol.AttemptOutboxBatchFrame{
		Type: protocol.RunnerMsgOutboxBatch, AttemptID: df1.AttemptID, LeaseToken: df1.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "evt_rq_run", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptRunning)}, TS: time.Now().UnixMilli(),
		}},
	})
	deadline = time.Now().Add(3 * time.Second)
	for {
		att, _ := st.GetAttemptRecord(ctx, df1.AttemptID)
		if att.State == protocol.AttemptRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Turn 1 did not enter running: %+v", att)
		}
		time.Sleep(20 * time.Millisecond)
	}
	resp, raw = doReq(http.MethodPost, "/api/tasks/"+rqResp.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Turn 2 after remote origin added", Mode: protocol.FollowupModeQueue,
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("queue remote followup (%d): %s", resp.StatusCode, string(raw))
	}
	// Simulate user adding origin on remote machine before Turn 1 finishes!
	rpcMu.Lock()
	inspectIdentities["/home/orbit/remote-queue"] = "github.com/example/remote-upgraded"
	rpcMu.Unlock()
	writeWS(protocol.AttemptOutboxBatchFrame{
		Type: protocol.RunnerMsgOutboxBatch, AttemptID: df1.AttemptID, LeaseToken: df1.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2, EventID: "evt_rq_done", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptSucceeded)}, TS: time.Now().UnixMilli(),
		}},
	})
	var df2 protocol.AttemptDispatchFrame
	select {
	case df2 = <-dispatchedCh:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for remote Turn 2 auto-consumed dispatch (WS read loop deadlocked?)")
	}
	if df2.RepoIdentity != "github.com/example/remote-upgraded" {
		t.Fatalf("expected Turn 2 dispatched with upgraded remote repoIdentity, got %q", df2.RepoIdentity)
	}
}
