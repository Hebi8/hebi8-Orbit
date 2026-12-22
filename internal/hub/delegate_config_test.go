package hub_test

import (
	"maps"
	"net/http"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestDelegateSendInheritsChildFollowupPreferences(t *testing.T) {
	t.Parallel()
	_, st, ts, token := setupSubsessionHub(t)
	ctx := t.Context()
	parent, err := st.CreateTask(ctx, store.CreateTaskParams{ProjectID: "demo-app", Goal: "coordinate", MachineID: "hub-node", CreateAttempt: true})
	if err != nil {
		t.Fatal(err)
	}
	child, err := st.CreateTask(ctx, store.CreateTaskParams{ParentTaskID: parent.Task.TaskID, ProjectID: "demo-app", Goal: "implement", MachineID: "hub-node"})
	if err != nil {
		t.Fatal(err)
	}
	id := child.Task.TaskID
	cfg := map[string]string{"mode": "auto", "model": "model-a", "thought_level": "high"}
	res, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+id+"/followup", protocol.FollowupTaskRequest{Message: "first", Config: cfg}, nil)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("followup %d: %s", res.StatusCode, body)
	}
	res, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/runner/delegate/send", map[string]string{"parentTaskId": parent.Task.TaskID, "parentAttemptId": parent.Attempt.AttemptID, "childTaskId": id, "message": "continue"}, map[string]string{"X-Orbit-Machine-Id": "hub-node", "Authorization": "Bearer " + token})
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("delegate send %d: %s", res.StatusCode, body)
	}
	_, snapshot, err := st.PeekNextPendingInput(ctx, id, "")
	if err != nil || snapshot == nil || !maps.Equal(snapshot.DesiredConfig, cfg) || snapshot.ExplicitFullPermission {
		t.Fatalf("delegate snapshot %+v, err=%v", snapshot, err)
	}
}
