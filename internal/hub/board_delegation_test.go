package hub_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestBoardWorkerStreamAndChildTaskRouting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, _ := setupSecuredHub(t, "")

	// Create parent task and a virtual child worker task linked via parent_task_id + board_members.worker_task_id
	parent, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Parent", Goal: "Coordinate", MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	child, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Worker Child", Goal: "Build UI", MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	err = st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET parent_task_id = ? WHERE task_id = ?`, parent.Task.TaskID, child.Task.TaskID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO board_members (task_id, project_id, member_name, machine_id, adapter, state, last_consumed_seq, worker_task_id, updated_at)
			VALUES (?, 'demo-app', 'child-worker', 'hub-node', 'agy', 'working', 0, ?, ?)
		`, parent.Task.TaskID, child.Task.TaskID, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO board_members (task_id, project_id, member_name, machine_id, adapter, state, last_consumed_seq, worker_task_id, updated_at)
			VALUES (?, 'demo-app', 'native-worker', 'hub-node', 'agy', 'working', 0, NULL, ?)
		`, parent.Task.TaskID, now); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Post @child-worker on parent board -> routes followup to child task AND marks board message consumed!
	resp, raw := doHubJSON(t, ts, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName:    "human",
		TargetMention: "@child-worker",
		Body:          "Please add dark mode",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("post board @child-worker failed (%d): %s", resp.StatusCode, string(raw))
	}
	var msg protocol.BoardMessage
	_ = json.Unmarshal(raw, &msg)
	if msg.Status != protocol.BoardMessageConsumed {
		t.Fatalf("expected board message to child-worker marked consumed, got %+v", msg)
	}

	// 2. Worker stream for child-worker reports privateStreamAvailable=true with child task events!
	resp, raw = doHubJSON(t, ts, http.MethodGet, "/api/tasks/"+parent.Task.TaskID+"/workers/child-worker/stream", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get child-worker stream failed (%d): %s", resp.StatusCode, string(raw))
	}
	var childStream protocol.WorkerStreamResponse
	_ = json.Unmarshal(raw, &childStream)
	if !childStream.PrivateStreamAvailable || len(childStream.Events) == 0 {
		t.Fatalf("expected child-worker privateStreamAvailable=true with events, got %+v", childStream)
	}

	// 3. Worker stream for native-worker honestly reports privateStreamAvailable=false + non-empty streamNotice!
	resp, raw = doHubJSON(t, ts, http.MethodGet, "/api/tasks/"+parent.Task.TaskID+"/workers/native-worker/stream", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get native-worker stream failed (%d): %s", resp.StatusCode, string(raw))
	}
	var nativeStream protocol.WorkerStreamResponse
	_ = json.Unmarshal(raw, &nativeStream)
	if nativeStream.PrivateStreamAvailable || nativeStream.StreamNotice == "" {
		t.Fatalf("expected native-worker privateStreamAvailable=false with streamNotice, got %+v", nativeStream)
	}
}
