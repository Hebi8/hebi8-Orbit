package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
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
		{"git", "remote", "add", "origin", originURL},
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
