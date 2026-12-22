package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestHub_PendingQueueUsesItemPersistedRouteAndRecordsBlock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, runnerToken := setupSubsessionHub(t)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn := dialTestRunnerWS(t, ctx, wsURL, "hub-node", "run_qroute_1", runnerToken)
	defer conn.CloseNow()

	// Create a dynamic project with 2 locations (LocA default, LocB secondary) on the same part.
	rootDir := t.TempDir()
	dirA := filepath.Join(rootDir, "loc-a")
	dirB := filepath.Join(rootDir, "loc-b")
	_ = os.MkdirAll(dirA, 0o755)
	_ = os.MkdirAll(dirB, 0o755)
	rAllow, bAllow := doJSONReq(t, http.MethodPatch, ts.URL+"/api/machines/hub-node", protocol.UpdateMachineRequest{
		AllowedRoots: []string{rootDir},
	}, nil)
	if rAllow.StatusCode != http.StatusOK {
		t.Fatalf("update allowedRoots: %d %s", rAllow.StatusCode, bAllow)
	}
	rProj, bProj := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects", protocol.CreateProjectRequest{
		DisplayName: "MultiLoc Queue App",
		MachineID:   "hub-node",
		RepoPath:    dirA,
		AllowFolder: true,
	}, nil)
	if rProj.StatusCode != http.StatusCreated {
		t.Fatalf("create project: %d %s", rProj.StatusCode, bProj)
	}
	var projResp protocol.CreateProjectResponse
	_ = json.Unmarshal(bProj, &projResp)
	proj := projResp.Project
	partID := proj.Parts[0].PartID
	locA := proj.Parts[0].Locations[0].LocationID

	_, locBView, _, err := st.CreateProjectLocation(ctx, proj.ProjectID, partID, protocol.CreateProjectLocationRequest{
		MachineID: "hub-node",
		AbsPath:   dirB,
		Isolation: protocol.IsolationInPlace,
	}, nil, "", "human")
	if err != nil {
		t.Fatalf("add location B failed: %v", err)
	}
	locB := locBView.LocationID

	// Create task pinned to Location A.
	rTask, bTask := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/"+proj.ProjectID+"/tasks", protocol.CreateTaskRequest{
		Title:      "Queue Route Task",
		Goal:       "initial work on loc A",
		PartID:     partID,
		LocationID: locA,
	}, nil)
	if rTask.StatusCode != http.StatusCreated {
		t.Fatalf("create task: %d %s", rTask.StatusCode, bTask)
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(bTask, &created)
	att1, err := st.GetAttemptRecord(ctx, created.Attempt.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.TryBindAttemptDispatched(ctx, att1.AttemptID, "run_qroute_1")

	// Queue a followup whose persisted route_json explicitly points to Location B.
	if _, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:     created.Task.TaskID,
		Body:       "continue on loc B",
		Mode:       protocol.FollowupModeQueue,
		MachineID:  "hub-node",
		Adapter:    protocol.AdapterAgy,
		PartID:     partID,
		LocationID: locB,
		Isolation:  protocol.IsolationInPlace,
		Anchor: &protocol.ProjectAnchorConfig{
			Machine:  "hub-node",
			RepoPath: dirB,
		},
		ActorKind:  protocol.ActorHuman,
		ActorID:    "human",
		LeaseTTLMs: 45000,
	}); err != nil {
		t.Fatalf("queue followup with route B failed: %v", err)
	}

	// Delete Location A while task's stored location_id still points to Location A!
	if _, _, err := st.DeleteProjectLocation(ctx, proj.ProjectID, partID, locA, "human"); err != nil {
		t.Fatalf("delete locA failed: %v", err)
	}

	// Finish attempt 1 via WebSocket outbox -> Hub auto-consumes queued item using its persisted route B!
	now := time.Now().UnixMilli()
	outboxFrame, _ := json.Marshal(protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_qr_done_1",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":            string(protocol.AttemptSucceeded),
					"completionSource": string(protocol.CompletionPromptEndTurn),
				},
				TS: now,
			},
		},
	})
	if err := conn.Write(ctx, 1, outboxFrame); err != nil {
		t.Fatalf("send outbox finish: %v", err)
	}

	deadline := time.Now().Add(4 * time.Second)
	var att2 *protocol.AttemptView
	for time.Now().Before(deadline) {
		tl, err := st.GetTaskTimeline(ctx, created.Task.TaskID, 0, false)
		if err == nil && len(tl.Attempts) >= 2 {
			a := tl.Attempts[1]
			att2 = &a
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if att2 == nil {
		t.Fatal("queued input pointing to Location B did NOT dispatch after deleting Location A")
	}
	if att2.LocationID != locB || att2.PartID != partID {
		t.Fatalf("expected attempt 2 dispatched to locB=%s part=%s, got loc=%s part=%s", locB, partID, att2.LocationID, att2.PartID)
	}

	// Now queue a 3rd input pinned to Location B, DELETE Location B (leaving zero usable locations),
	// and finish attempt 2 -> task MUST record a clear visible dispatch_blocked reason instead of silently spinning!
	att2Rec, err := st.GetAttemptRecord(ctx, att2.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.TryBindAttemptDispatched(ctx, att2Rec.AttemptID, "run_qroute_1")
	if _, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:     created.Task.TaskID,
		Body:       "needs deleted loc B",
		Mode:       protocol.FollowupModeQueue,
		MachineID:  "hub-node",
		Adapter:    protocol.AdapterAgy,
		PartID:     partID,
		LocationID: locB,
		Isolation:  protocol.IsolationInPlace,
		Anchor: &protocol.ProjectAnchorConfig{
			Machine:  "hub-node",
			RepoPath: dirB,
		},
		ActorKind:  protocol.ActorHuman,
		ActorID:    "human",
		LeaseTTLMs: 45000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.DeleteProjectLocation(ctx, proj.ProjectID, partID, locB, "human"); err != nil {
		t.Fatalf("delete locB failed: %v", err)
	}

	outboxFrame2, _ := json.Marshal(protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  att2Rec.AttemptID,
		LeaseToken: att2Rec.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_qr_done_2",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":            string(protocol.AttemptSucceeded),
					"completionSource": string(protocol.CompletionPromptEndTurn),
				},
				TS: now + 100,
			},
		},
	})
	if err := conn.Write(ctx, 1, outboxFrame2); err != nil {
		t.Fatal(err)
	}

	deadline = time.Now().Add(4 * time.Second)
	sawBlocked := false
	for time.Now().Before(deadline) {
		tl, err := st.GetTaskTimeline(ctx, created.Task.TaskID, 0, false)
		if err == nil {
			for _, ev := range tl.Events {
				if ev.Kind == protocol.EventQueueUpdated && ev.Payload["action"] == "dispatch_blocked" {
					if reason, _ := ev.Payload["reason"].(string); strings.TrimSpace(reason) != "" {
						sawBlocked = true
						break
					}
				}
			}
			if sawBlocked && tl.Task.State == protocol.TaskStateWaitingResource {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !sawBlocked {
		t.Fatal("expected visible queue.updated(dispatch_blocked) reason when no usable location exists")
	}
	notices, err := st.ListTasksPendingQueueDrain(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range notices {
		if n.TaskID == created.Task.TaskID {
			t.Fatalf("pending_queue_drain should be cleared after recording dispatch_blocked to prevent silent loop")
		}
	}

	// Verify waiting_reason is set while blocked, and deleting the blocked head item restores idle task to in_review & clears waiting_reason!
	blockedTask, err := st.GetTask(ctx, created.Task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if blockedTask.State != protocol.TaskStateWaitingResource || strings.TrimSpace(blockedTask.WaitingReason) == "" {
		t.Fatalf("expected waiting_resource with non-empty waitingReason, got state=%s reason=%q", blockedTask.State, blockedTask.WaitingReason)
	}
	pendingList, err := st.ListPendingInputs(ctx, created.Task.TaskID)
	if err != nil || len(pendingList) != 1 {
		t.Fatalf("expected 1 blocked pending input, got %+v (err=%v)", pendingList, err)
	}
	rDelQ, bDelQ := doJSONReq(t, http.MethodDelete, ts.URL+"/api/tasks/"+created.Task.TaskID+"/queue/"+pendingList[0].InputID, nil, nil)
	if rDelQ.StatusCode != http.StatusOK {
		t.Fatalf("delete blocked queue head failed: %d %s", rDelQ.StatusCode, bDelQ)
	}
	recoveredTask, err := st.GetTask(ctx, created.Task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if recoveredTask.State != protocol.TaskStateInReview || recoveredTask.WaitingReason != "" {
		t.Fatalf("expected idle task recovered to in_review with empty waitingReason after deleting blocked head, got state=%s reason=%q", recoveredTask.State, recoveredTask.WaitingReason)
	}

	// Verify 0-Part project still rejects an explicit deleted locationId rather than falling back!
	if _, _, err := st.DeleteProjectPart(ctx, proj.ProjectID, partID, "human"); err != nil {
		t.Fatalf("delete last part failed: %v", err)
	}
	rBadZero, bBadZero := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/"+proj.ProjectID+"/tasks", protocol.CreateTaskRequest{
		Title:      "Zero Part Explicit Loc",
		Goal:       "should reject deleted loc",
		LocationID: locB,
	}, nil)
	if rBadZero.StatusCode == http.StatusCreated {
		t.Fatalf("expected 0-part project with explicit deleted locationId to fail, got 201 %s", bBadZero)
	}
}
