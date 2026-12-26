package hub_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestFilePreviewEndpointsForWorktreeAndMachineFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	docsDir := filepath.Join(repoDir, "docs")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mdPath := filepath.Join(docsDir, "guide.md")
	svgPath := filepath.Join(docsDir, "diagram.svg")
	_ = os.WriteFile(mdPath, []byte("# Guide\n\n![diagram](./diagram.svg)\n"), 0o644)
	_ = os.WriteFile(svgPath, []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), 0o644)

	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(dataDir, 0o755)
	_ = os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte("schemaVersion: 1\nmachines:\n  hub-node:\n    displayName: \"hub-node\"\n    transport: \"local_ws\"\n    capabilities: [\"primary-dev\"]\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cfgDir, "projects.yaml"), []byte("schemaVersion: 1\nprojects:\n  demo-app:\n    displayName: \"demo-app\"\n    repoIdentity: \"git:demo\"\n    defaultBranch: \"main\"\n    defaultCapability: \"primary-dev\"\n    defaultAdapter: \"codex\"\n    ideScheme: \"cursor\"\n    anchors:\n      primary-dev:\n        machine: \"hub-node\"\n        repoPath: \""+repoDir+"\"\n"), 0o644)

	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := protocol.DefaultHubConfig()
	cfg.ConfigDir = cfgDir
	cfg.DataDir = dataDir
	cfg.DevOpen = true
	cfg.DevToken = "preview-test-tok"
	srv, err := hub.NewServer(ctx, hub.ServerOptions{HubConfig: cfg, Store: st})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()

	if _, err := st.UpdateMachineMetadata(ctx, "hub-node", protocol.UpdateMachineRequest{AllowedRoots: []string{tmp}}, "human"); err != nil {
		t.Fatal(err)
	}

	doGet := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.RemoteAddr = "127.0.0.1:43100"
		req.Header.Set("X-Orbit-Dev-Token", cfg.DevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	taskRes, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:          "demo-app",
		Title:              "Preview worktree docs",
		Goal:               "Inspect docs",
		RequiredCapability: "primary-dev",
		Adapter:            protocol.AdapterCodex,
		CreatedBy:          protocol.TaskCreatedByHuman,
		MachineID:          "hub-node",
		Isolation:          protocol.IsolationWorktree,
		WorktreePath:       repoDir,
		Prompt:             "Inspect docs",
		TriggerKind:        protocol.TriggerInitial,
		CreateAttempt:      true,
		LeaseTTLMs:         60000,
		ActorID:            "human",
		ActorKind:          protocol.ActorHuman,
	})
	if err != nil {
		t.Fatal(err)
	}

	rec := doGet("/api/tasks/" + taskRes.Task.TaskID + "/folder-file?inline=1&path=" + url.QueryEscape("docs/guide.md"))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/markdown") || !strings.Contains(rec.Body.String(), "# Guide") {
		t.Fatalf("inline markdown preview failed: code=%d ct=%q body=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	rec = doGet("/api/machines/hub-node/file?inline=1&path=" + url.QueryEscape(svgPath))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("machine file svg preview failed: code=%d ct=%q body=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
}
