package hub_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestProjectWorktreePreference_ValidateBeforePersistAndProjectWide(t *testing.T) {
	t.Parallel()
	_, ts, _, dataDir := newOnboardingTestServer(t, true)
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir+"/orbit.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	// Create a project with 2 Git locations on 2 machines (both start as worktree)
	repoDir := t.TempDir()
	proj, _, err := st.CreateDynamicProject(ctx, "proj_wt", protocol.ProjectConfig{
		DisplayName:       "WT Project",
		RepoIdentity:      "github.com/example/wt",
		DefaultBranch:     "main",
		DefaultCapability: "primary-dev",
		DefaultAdapter:    protocol.AdapterAgy,
		Anchors: map[string]protocol.ProjectAnchorConfig{
			"primary-dev": {Machine: "primary-box", RepoPath: repoDir},
		},
	}, dataDir+"/git/proj_wt.git", "tester")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	partID := proj.Parts[0].PartID
	if _, _, _, err := st.CreateProjectLocation(ctx, "proj_wt", partID, protocol.CreateProjectLocationRequest{
		MachineID: "remote-mac",
		AbsPath:   "/srv/remote/wt",
		Isolation: protocol.IsolationWorktree,
	}, &protocol.LocationRuntimeState{Exists: true, IsGit: true}, "", "tester"); err != nil {
		t.Fatalf("create second location: %v", err)
	}

	// 1. Invalid task creation (ImportDirtyWorkspace on remote_ws fails validation) MUST NOT mutate project isolation!
	useWTFalse := false
	badResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/proj_wt/tasks", protocol.CreateTaskRequest{
		Goal:                 "should fail validation",
		MachineID:            "remote-mac",
		Adapter:              protocol.AdapterAgy,
		UseWorktree:          &useWTFalse,
		ImportDirtyWorkspace: true,
	}, devHdrs)
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for remote dirty workspace import, got %d", badResp.StatusCode)
	}
	projAfterBad, err := st.GetProject(ctx, "proj_wt")
	if err != nil {
		t.Fatal(err)
	}
	for _, loc := range projAfterBad.Parts[0].Locations {
		if loc.Isolation != protocol.IsolationWorktree {
			t.Fatalf("validation-failed request mutated location %s isolation to %s", loc.LocationID, loc.Isolation)
		}
	}

	// 2. Valid task creation with useWorktree=false MUST update ALL Git locations on the project uniformly!
	okResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/proj_wt/tasks", protocol.CreateTaskRequest{
		Goal:        "valid in-place task",
		MachineID:   "primary-box",
		Adapter:     protocol.AdapterAgy,
		UseWorktree: &useWTFalse,
	}, devHdrs)
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for valid task, got %d", okResp.StatusCode)
	}
	projAfterOK, err := st.GetProject(ctx, "proj_wt")
	if err != nil {
		t.Fatal(err)
	}
	if len(projAfterOK.Parts[0].Locations) != 2 {
		t.Fatalf("expected 2 locations, got %d", len(projAfterOK.Parts[0].Locations))
	}
	for _, loc := range projAfterOK.Parts[0].Locations {
		if loc.Isolation != protocol.IsolationInPlace {
			t.Fatalf("expected all project Git locations updated to in_place, location %s (%s) still %s",
				loc.LocationID, loc.MachineID, loc.Isolation)
		}
	}
}

func TestIdempotentCreateTaskDoesNotRollbackWorktreePrefAndNewLocationInherits(t *testing.T) {
	t.Parallel()
	_, ts, _, dataDir := newOnboardingTestServer(t, true)
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir+"/orbit.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}
	proj, _, err := st.CreateDynamicProject(ctx, "proj_idemp_wt", protocol.ProjectConfig{
		DisplayName:       "Idemp WT",
		RepoIdentity:      "github.com/example/idemp-wt",
		DefaultBranch:     "main",
		DefaultCapability: "primary-dev",
		DefaultAdapter:    protocol.AdapterAgy,
		Anchors: map[string]protocol.ProjectAnchorConfig{
			"primary-dev": {Machine: "primary-box", RepoPath: t.TempDir()},
		},
	}, dataDir+"/git/proj_idemp_wt.git", "tester")
	if err != nil {
		t.Fatal(err)
	}

	useWTTrue := true
	useWTFalse := false

	// 1. Task 1 created with idempotencyKey="k1" and useWorktree=true
	r1 := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/proj_idemp_wt/tasks", protocol.CreateTaskRequest{
		Goal:           "task 1",
		IdempotencyKey: "k1",
		UseWorktree:    &useWTTrue,
	}, devHdrs)
	r1.Body.Close()
	if r1.StatusCode != http.StatusCreated {
		t.Fatalf("task 1 status=%d", r1.StatusCode)
	}

	// 2. Task 2 switches project preference to in_place (useWorktree=false)
	r2 := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/proj_idemp_wt/tasks", protocol.CreateTaskRequest{
		Goal:        "task 2",
		UseWorktree: &useWTFalse,
	}, devHdrs)
	r2.Body.Close()
	if r2.StatusCode != http.StatusCreated {
		t.Fatalf("task 2 status=%d", r2.StatusCode)
	}

	// 3. Replaying Task 1 with idempotencyKey="k1" & useWorktree=true MUST NOT roll back project to worktree!
	r1Replay := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/proj_idemp_wt/tasks", protocol.CreateTaskRequest{
		Goal:           "task 1",
		IdempotencyKey: "k1",
		UseWorktree:    &useWTTrue,
	}, devHdrs)
	r1Replay.Body.Close()
	if r1Replay.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on idempotent replay, got %d", r1Replay.StatusCode)
	}

	afterReplay, err := st.GetProject(ctx, "proj_idemp_wt")
	if err != nil {
		t.Fatal(err)
	}
	if got := afterReplay.Parts[0].Locations[0].Isolation; got != protocol.IsolationInPlace {
		t.Fatalf("idempotent replay rolled back project isolation: got %q want in_place", got)
	}

	// 4. Adding a new Git location without explicit isolation MUST inherit project's current in_place preference!
	_, newLoc, _, err := st.CreateProjectLocation(ctx, "proj_idemp_wt", proj.Parts[0].PartID, protocol.CreateProjectLocationRequest{
		MachineID: "remote-mac",
		AbsPath:   "/srv/remote/idemp-wt",
	}, &protocol.LocationRuntimeState{Exists: true, IsGit: true}, "", "tester")
	if err != nil {
		t.Fatalf("create second location: %v", err)
	}
	if newLoc.Isolation != protocol.IsolationInPlace {
		t.Fatalf("expected new Git location to inherit in_place, got %q", newLoc.Isolation)
	}
}

func TestYAMLSyncNewAnchorInheritsProjectWorktreePreference(t *testing.T) {
	t.Parallel()
	_, ts, _, dataDir := newOnboardingTestServer(t, true)
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir+"/orbit.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	projCfg := protocol.ProjectConfig{
		DisplayName:       "YAML Sync Proj",
		RepoIdentity:      "github.com/example/yaml-sync",
		DefaultBranch:     "main",
		DefaultCapability: "primary-dev",
		DefaultAdapter:    protocol.AdapterAgy,
		Anchors: map[string]protocol.ProjectAnchorConfig{
			"primary-dev": {Machine: "primary-box", RepoPath: t.TempDir()},
		},
	}
	if _, _, err := st.CreateDynamicProject(ctx, "proj_yaml_iso", projCfg, dataDir+"/git/proj_yaml_iso.git", "tester"); err != nil {
		t.Fatal(err)
	}
	// Turn off Worktree on the project (in_place)
	useWTFalse := false
	resp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/proj_yaml_iso/tasks", protocol.CreateTaskRequest{
		Goal:        "set project to in_place",
		UseWorktree: &useWTFalse,
	}, devHdrs)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task status=%d", resp.StatusCode)
	}

	// Now YAML registry sync adds a second Git anchor on remote-mac
	projCfg.Anchors["macos-env"] = protocol.ProjectAnchorConfig{
		Machine:  "remote-mac",
		RepoPath: "/Users/dev/yaml-sync",
	}
	if err := st.SyncRegistry(ctx, dataDir, protocol.ProjectsConfig{
		SchemaVersion: 1,
		Projects:      map[string]protocol.ProjectConfig{"proj_yaml_iso": projCfg},
	}, protocol.MachinesConfig{SchemaVersion: 1}); err != nil {
		t.Fatalf("SyncRegistry: %v", err)
	}
	proj, err := st.GetProject(ctx, "proj_yaml_iso")
	if err != nil {
		t.Fatal(err)
	}
	foundRemote := false
	for _, pt := range proj.Parts {
		for _, loc := range pt.Locations {
			if loc.MachineID == "remote-mac" {
				foundRemote = true
				if loc.Isolation != protocol.IsolationInPlace {
					t.Fatalf("YAML-synced new Git anchor location got isolation=%q, want inherited in_place", loc.Isolation)
				}
			}
		}
	}
	if !foundRemote {
		t.Fatalf("expected remote-mac location created by YAML sync")
	}
}
