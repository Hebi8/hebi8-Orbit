package hub_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestCheckpointWithdrawAndDismissedCompleteHTTP(t *testing.T) {
	t.Parallel()
	_, st, ts, _ := setupSubsessionHub(t)
	ctx := context.Background()

	// Active task so follow-up is queued in task_pending_inputs
	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		Title:         "HTTP Checkpoint Task",
		Goal:          "Run",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
		LeaseTTLMs:    60000,
	})
	if err != nil {
		t.Fatal(err)
	}
	dlvID := "dlv_http_cp_1"
	if _, err := st.CreateManualImportDelivery(ctx, store.ManualImportParams{
		DeliveryID:      dlvID,
		ProjectID:       "demo-app",
		TaskID:          created.Task.TaskID,
		Title:           "HTTP Checkpoint Task",
		Summary:         "Ready",
		SourceMachineID: "hub-node",
		BaseSHA:         "1111111111111111111111111111111111111111",
		HeadSHA:         "2222222222222222222222222222222222222222",
		GitRef:          "refs/orbit/deliveries/" + dlvID,
		Kind:            protocol.DeliveryCodeDiff,
		ActorID:         "human",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Mark Checkpoint -> Enqueue follow-up -> Withdraw follow-up -> reopen-review MUST return 409 ERR_CHECKPOINT_LOCKED
	resp, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/deliveries/"+dlvID+"/complete-review", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("complete-review failed (%d): %s", resp.StatusCode, string(body))
	}
	subRes, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:           created.Task.TaskID,
		Body:             "Queued after checkpoint",
		Mode:             protocol.FollowupModeQueue,
		MachineID:        "hub-node",
		Adapter:          protocol.AdapterAgy,
		AnchorCapability: "primary-dev",
		ActorKind:        protocol.ActorHuman,
		ActorID:          "human",
	})
	if err != nil || subRes.PendingInput == nil {
		t.Fatalf("expected queued input, got %+v err=%v", subRes, err)
	}
	if _, err := st.DeletePendingInput(ctx, created.Task.TaskID, subRes.PendingInput.InputID, "human"); err != nil {
		t.Fatal(err)
	}
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/deliveries/"+dlvID+"/reopen-review", nil, nil)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "ERR_CHECKPOINT_LOCKED") {
		t.Fatalf("expected 409 ERR_CHECKPOINT_LOCKED after withdraw, got %d: %s", resp.StatusCode, string(body))
	}

	// 2. Dismissed inbox item -> complete-review returns 409 ERR_REVIEW_NOT_OPEN
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE inbox_items SET state = 'dismissed', resolved_at = NULL WHERE inbox_id = ?`, "inb:dlv:"+dlvID); err != nil {
		t.Fatal(err)
	}
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/deliveries/"+dlvID+"/complete-review", nil, nil)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "ERR_REVIEW_NOT_OPEN") {
		t.Fatalf("expected 409 ERR_REVIEW_NOT_OPEN for dismissed delivery, got %d: %s", resp.StatusCode, string(body))
	}

	// 3. Missing inbox item -> complete-review returns 404
	if _, err := st.WriteDB().ExecContext(ctx, `DELETE FROM inbox_items WHERE inbox_id = ?`, "inb:dlv:"+dlvID); err != nil {
		t.Fatal(err)
	}
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/deliveries/"+dlvID+"/complete-review", nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for missing inbox item, got %d: %s", resp.StatusCode, string(body))
	}
}
