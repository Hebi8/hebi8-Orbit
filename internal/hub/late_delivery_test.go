package hub_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func setupLateDelivery(t *testing.T) (*httptest.Server, *store.Store, protocol.TaskSummary) {
	t.Helper()
	ctx := t.Context()
	fake := &fakeRyugiRunner{handler: func(args []string) ([]byte, error) {
		if args[0] == "start" {
			return []byte(`{"schema":"ryugi.cli/v1","outcome":"success","data":{"url":"http://127.0.0.1:27329/html/demo"}}`), nil
		}
		return []byte(`{"schema":"ryugi.cli/v1","outcome":"success","data":{"sections":{"threads":{"items":[{"id":"thread","status":"open","messages":[{"id":"note","author":"human","text":"Check this version"}]}]}}}}`), nil
	}}
	srv, st, _, dataDir := setupTestHub(t, func(cfg *protocol.HubConfig) { cfg.DevOpen = true }, fake)
	t.Cleanup(func() { _ = gitops.RemoveFrozenDir(filepath.Join(dataDir, "deliveries")) })
	t.Cleanup(srv.Shutdown)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	repo := t.TempDir()
	initTestGitRepo(t, repo, "https://github.com/example-org/demo-app")
	base := runGitForHubTest(t, repo, "rev-parse", "HEAD")
	dir := filepath.Join(repo, ".ryugi", "artifacts", "html", "demo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<p>Late checkpoint</p>"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForHubTest(t, repo, "add", ".")
	runGitForHubTest(t, repo, "commit", "-m", "add review artifact")
	head := runGitForHubTest(t, repo, "rev-parse", "HEAD")
	mirror := filepath.Join(dataDir, "git", "demo-app.git")
	if err := gitops.EnsureBareMirror(ctx, mirror); err != nil {
		t.Fatal(err)
	}
	runGitForHubTest(t, mirror, "fetch", repo, base+":refs/orbit/deliveries/dlv_current", head+":refs/orbit/deliveries/dlv_late")

	cr, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		Goal: "Review historical changes", CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The second delivery arrives after the attempt already closed.
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "run_review", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr.Attempt.AttemptID, LeaseToken: cr.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "current", FrameType: protocol.OutboxFrameDeliveryPublished,
				Payload: map[string]any{"deliveryId": "dlv_current", "baseSha": base, "headSha": base}},
			{OutboxSeq: 2, EventID: "done", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "succeeded"}},
			{OutboxSeq: 3, EventID: "late", FrameType: protocol.OutboxFrameDeliveryPublished,
				Payload: map[string]any{"deliveryId": "dlv_late", "baseSha": base, "headSha": head}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	task, err := st.GetTask(ctx, cr.Task.TaskID)
	if err != nil || task.LatestDeliveryID != "dlv_current" {
		t.Fatalf("current delivery = %q, err=%v", task.LatestDeliveryID, err)
	}
	return ts, st, task
}

func checkLateReview(t *testing.T, st *store.Store, before protocol.TaskSummary, source protocol.AnnotationSource) {
	t.Helper()
	ctx := t.Context()
	dlv, _, anns, _, err := st.GetDeliveryDetail(ctx, "dlv_late")
	if err != nil || !dlv.LateArrival || len(anns) != 1 || anns[0].Source != source || anns[0].DeliveryID != "dlv_late" {
		t.Fatalf("expected one %s annotation on the late checkpoint: %+v, %v", source, anns, err)
	}
	after, err := st.GetTask(ctx, before.TaskID)
	if err != nil || after.LatestDeliveryID != before.LatestDeliveryID || after.ReadyVersion != before.ReadyVersion {
		t.Fatalf("late review changed current delivery or readiness: %+v, %v", after, err)
	}
	var cards int
	if err := st.ReadDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM inbox_items WHERE inbox_id = 'inb:dlv:dlv_late'").Scan(&cards); err != nil || cards != 0 {
		t.Fatalf("late delivery inbox cards = %d, err=%v", cards, err)
	}
}

func TestLateDeliveryAcceptsAnnotations(t *testing.T) {
	t.Parallel()
	ts, st, task := setupLateDelivery(t)
	resp, body := doHubJSON(t, ts, http.MethodPost, "/api/deliveries/dlv_late/annotations", protocol.CreateAnnotationRequest{
		Source: protocol.AnnotationSourceDiffDrawer,
		Anchor: protocol.AnnotationAnchor{Path: ".ryugi/artifacts/html/demo/index.html", Side: "new", StartLine: 1, EndLine: 1},
		Body:   "Review the late checkpoint",
	}, nil)
	var result protocol.CreateAnnotationResponse
	if resp.StatusCode != http.StatusCreated || json.Unmarshal(body, &result) != nil || !result.Created {
		t.Fatalf("create late annotation = %d: %s", resp.StatusCode, body)
	}
	checkLateReview(t, st, task, protocol.AnnotationSourceDiffDrawer)
}

func TestLateDeliveryAllowsRyugiOpenAndCommentSync(t *testing.T) {
	t.Parallel()
	ts, st, task := setupLateDelivery(t)
	resp, body := doHubJSON(t, ts, http.MethodPost, "/api/deliveries/dlv_late/ryugi/open", nil, nil)
	var opened protocol.RyugiOpenResponse
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &opened) != nil || opened.OpenURL == "" || len(opened.RyugiBindings) != 1 {
		t.Fatalf("open late artifact = %d: %s", resp.StatusCode, body)
	}
	resp, body = doHubJSON(t, ts, http.MethodPost, "/api/deliveries/dlv_late/ryugi/sync", nil, nil)
	var synced protocol.RyugiSyncResponse
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &synced) != nil || synced.NewAnnotations != 1 || len(synced.Errors) != 0 {
		t.Fatalf("sync late artifact = %d: %s", resp.StatusCode, body)
	}
	checkLateReview(t, st, task, protocol.AnnotationSourceRyugi)
}
