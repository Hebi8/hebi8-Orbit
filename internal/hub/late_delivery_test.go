package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestLateDeliveryRejectsAnnotations(t *testing.T) {
	env := setupBusHubEnv(t)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Late delivery",
		Goal:  "Verify stale checkpoint stays read-only",
	}, nil)
	if code != http.StatusCreated {
		t.Fatal(string(raw))
	}
	var pResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &pResp)
	parentID := pResp.Task.TaskID
	dfP1 := env.waitDispatchForTask(t, parentID, 5*time.Second)
	env.finishAttempt(t, dfP1, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfP1.AttemptID)
	// Late-arrival delivery MUST reject CreateAnnotation as read-only (409 Conflict)!
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO deliveries (
			delivery_id, project_id, task_id, attempt_id, source_machine_id, repo_identity,
			base_sha, head_sha, git_ref, kind, summary, manifest_json, late_arrival, created_at
		) VALUES (?, 'demo-app', ?, ?, 'hub-node', 'github.com/example-org/demo-app',
			'aaaa', 'bbbb', 'refs/orbit/deliveries/dlv_late_readonly_1', ?, 'late checkpoint', '{}', 1, ?)
	`, "dlv_late_readonly_1", parentID, dfP1.AttemptID, string(protocol.DeliveryCodeDiff), time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	annCode, annRaw := env.doAPI(t, http.MethodPost, "/api/deliveries/dlv_late_readonly_1/annotations", protocol.CreateAnnotationRequest{
		Source: protocol.AnnotationSourceDiffDrawer,
		Anchor: protocol.AnnotationAnchor{Path: "app.go", Side: "new", StartLine: 1, EndLine: 1},
		Body:   "must be rejected on late delivery",
	}, nil)
	if annCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when creating annotation on late_arrival delivery, got %d: %s", annCode, string(annRaw))
	}
}
