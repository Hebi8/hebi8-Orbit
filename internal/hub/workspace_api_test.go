package hub_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestBootstrapReturnsDefaultWorkspaceName(t *testing.T) {
	t.Parallel()
	_, _, ts := setupProjectHub(t, t.TempDir())
	resp, raw := doHubJSON(t, ts, http.MethodGet, "/api/bootstrap", nil, nil)
	var boot protocol.BootstrapResponse
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &boot) != nil || boot.WorkspaceName != "Home LAN" {
		t.Fatalf("default workspace = %q, HTTP %d", boot.WorkspaceName, resp.StatusCode)
	}
}

func createWorkspaceTask(t *testing.T, ts *httptest.Server, config map[string]string) protocol.CreateTaskResponse {
	t.Helper()
	resp, raw := doHubJSON(t, ts, http.MethodPost, "/api/projects/demo-app/tasks",
		protocol.CreateTaskRequest{Goal: "Write arch spec and code", Config: config}, nil)
	var task protocol.CreateTaskResponse
	if resp.StatusCode != http.StatusCreated || json.Unmarshal(raw, &task) != nil || task.Attempt == nil {
		t.Fatalf("create task = %d: %s", resp.StatusCode, raw)
	}
	return task
}

func getWorkspaceTimeline(t *testing.T, ts *httptest.Server, taskID, query string) protocol.TaskTimelineResponse {
	t.Helper()
	resp, raw := doHubJSON(t, ts, http.MethodGet, "/api/tasks/"+taskID+"/timeline"+query, nil, nil)
	var tl protocol.TaskTimelineResponse
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &tl) != nil {
		t.Fatalf("get timeline = %d: %s", resp.StatusCode, raw)
	}
	return tl
}

func TestTimelineRetainsTaskRuntimeConfig(t *testing.T) {
	t.Parallel()
	_, _, ts := setupProjectHub(t, t.TempDir())
	task := createWorkspaceTask(t, ts, map[string]string{"model": "opus-4.6", "thought_level": "high", "mode": "auto"})
	tl := getWorkspaceTimeline(t, ts, task.Task.TaskID, "")
	if tl.RuntimeConfig["model"] != "opus-4.6" || tl.RuntimeConfig["thought_level"] != "high" {
		t.Fatalf("unexpected runtime configuration: %+v", tl.RuntimeConfig)
	}
}

func mixedWorkspaceDelivery(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	ctx := t.Context()
	_, st, ts := setupProjectHub(t, t.TempDir())
	task := createWorkspaceTask(t, ts, nil)
	blobs := []protocol.BlobManifestItem{
		{Path: "docs/diagram.png", SHA256: strings.Repeat("1", 64), Size: 1024},
		{Path: "docs/arch.md", SHA256: strings.Repeat("2", 64), Size: 2048},
		{Path: "slides/review.pptx", SHA256: strings.Repeat("3", 64), Size: 4096},
	}
	for _, b := range blobs {
		if err := st.PutBlobRecord(ctx, b.SHA256, b.Size, t.TempDir()+"/"+b.SHA256); err != nil {
			t.Fatal(err)
		}
	}
	dlvRes, err := st.CreateManualImportDelivery(ctx, store.ManualImportParams{
		ProjectID:       "demo-app",
		TaskID:          task.Task.TaskID,
		SourceMachineID: "hub-node",
		RepoIdentity:    "github.com/example-org/demo-app",
		BaseSHA:         "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		HeadSHA:         "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		GitRef:          "refs/orbit/deliveries/test",
		Kind:            protocol.DeliveryMixed,
		Summary:         "spec + slides + diagram",
		Manifest: protocol.DeliveryManifest{
			FilesChanged:   2,
			Insertions:     42,
			Deletions:      7,
			Blobs:          blobs,
			RyugiArtifacts: []string{"artboard/orbit-ux"},
		},
		ActorID: "test",
	})
	if err != nil {
		t.Fatalf("create delivery: %v", err)
	}
	frozen := t.TempDir()
	if _, _, err := st.SaveRyugiBindings(ctx, dlvRes.Delivery.DeliveryID, frozen, protocol.RyugiSyncReady, []protocol.RyugiBindingView{
		{
			BindingID:         "rb_1",
			DeliveryID:        dlvRes.Delivery.DeliveryID,
			ProjectID:         "demo-app",
			TaskID:            task.Task.TaskID,
			FrozenProjectDir:  frozen,
			ArtifactLocator:   "artboard/orbit-ux",
			DerivedArtifactID: "abc",
			OpenURL:           "https://orbit.example.ts.net:8443/artboard/abc",
			Active:            true,
		},
	}); err != nil {
		t.Fatalf("save ryugi binding: %v", err)
	}

	return ts, dlvRes.Delivery.DeliveryID
}

func TestGlobalArtifactsIncludeDocumentsAndRyugiButExcludeInlineImages(t *testing.T) {
	t.Parallel()
	ts, _ := mixedWorkspaceDelivery(t)
	resp, raw := doHubJSON(t, ts, http.MethodGet, "/api/artifacts", nil, nil)
	var arts protocol.ListArtifactsResponse
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &arts) != nil {
		t.Fatalf("list artifacts = %d: %s", resp.StatusCode, raw)
	}
	var locators []string
	for _, artifact := range arts.Artifacts {
		locators = append(locators, artifact.Locator)
	}
	slices.Sort(locators)
	if !slices.Equal(locators, []string{"artboard/orbit-ux", "docs/arch.md", "slides/review.pptx"}) {
		t.Fatalf("unexpected reusable artifacts: %v", locators)
	}
}

func TestDeletingOpenAnnotationReturnsNotFoundOnSecondDelete(t *testing.T) {
	t.Parallel()
	ts, deliveryID := mixedWorkspaceDelivery(t)
	resp, raw := doHubJSON(t, ts, http.MethodPost, "/api/deliveries/"+deliveryID+"/annotations", protocol.CreateAnnotationRequest{
		Source: protocol.AnnotationSourceDiffDrawer,
		Anchor: protocol.AnnotationAnchor{Path: "main.go", Side: "new", StartLine: 10, EndLine: 14, Quote: "return nil"},
		Body:   "handle error here",
	}, nil)
	var created protocol.CreateAnnotationResponse
	if resp.StatusCode != http.StatusCreated || json.Unmarshal(raw, &created) != nil {
		t.Fatalf("create annotation = %d: %s", resp.StatusCode, raw)
	}
	for _, want := range []int{http.StatusOK, http.StatusNotFound} {
		resp, _ := doHubJSON(t, ts, http.MethodDelete, "/api/annotations/"+created.Annotation.AnnotationID, nil, nil)
		if resp.StatusCode != want {
			t.Fatalf("delete annotation = %d, want %d", resp.StatusCode, want)
		}
	}
}

func TestGetTaskTimelineHTTP_InlineRecentRawOptInOnly(t *testing.T) {
	t.Parallel()
	_, st, ts := setupProjectHub(t, t.TempDir())
	ctx := t.Context()
	created := createWorkspaceTask(t, ts, nil)
	payload, _ := json.Marshal(map[string]any{"text": "inline-reply"})
	if _, err := st.WriteDB().ExecContext(ctx, `
		INSERT INTO events (event_id, stream_id, project_id, task_id, attempt_id, actor_kind, actor_id, kind, visibility, payload_json, created_at)
		VALUES (?, ?, 'demo-app', ?, ?, 'runner', 'hub-node', ?, 'raw_acp', ?, 1700000000100)
	`, "ev_http_inline_1", "task:"+created.Task.TaskID, created.Task.TaskID, created.Attempt.AttemptID, string(protocol.EventACPMessageBatch), string(payload)); err != nil {
		t.Fatalf("insert raw_acp event: %v", err)
	}

	light := getWorkspaceTimeline(t, ts, created.Task.TaskID, "?includeRaw=0")
	if len(light.RecentAttemptRaw) != 0 || len(light.AttemptRawComplete) != 0 {
		t.Fatal("default timeline contains recent raw events")
	}
	inline := getWorkspaceTimeline(t, ts, created.Task.TaskID, "?includeRaw=0&inlineRecentRaw=1")
	id := created.Attempt.AttemptID
	if len(inline.RecentAttemptRaw[id]) != 1 || !inline.AttemptRawComplete[id] {
		t.Fatalf("expected one complete raw event for %s", id)
	}
}
