package hub_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

type inboxCursor struct {
	*busHubTestEnv
	mailbox string
}

func setupInboxCursor(t *testing.T) inboxCursor {
	t.Helper()
	env := setupMultiProjectBus(t)
	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	var main protocol.Hebi8MainResponse
	if code != http.StatusOK || json.Unmarshal(raw, &main) != nil {
		t.Fatalf("main = %d: %s", code, raw)
	}
	return inboxCursor{env, "task:" + main.Task.TaskID}
}

func (env inboxCursor) create(t *testing.T, title string, last int64) string {
	t.Helper()
	ctx := t.Context()
	res, err := env.st.CreateTask(ctx, store.CreateTaskParams{ProjectID: "demo-app", Goal: title})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE human_participated_tasks SET last_event_seq=? WHERE task_id=?`, last, res.Task.TaskID); err != nil {
		t.Fatal(err)
	}
	return res.Task.TaskID
}

func (env inboxCursor) ingest(t *testing.T, taskID string, seq int64) {
	t.Helper()
	code, raw := env.doAPI(t, http.MethodPost, "/api/v1/bus/ingest", map[string]any{
		"topic_id": "hebi8:inbox", "topic_kind": "custom", "suppress_wake": true,
		"dedup_key": fmt.Sprintf("interleaved-%d", seq), "title": "Progress",
		"payload": map[string]any{"task_id": taskID, "event_seq": seq},
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("ingest = %d: %s", code, raw)
	}
}

func (env inboxCursor) ack(t *testing.T, req protocol.Hebi8InboxAckRequest, unread int, remaining ...int64) protocol.Hebi8InboxAckResponse {
	t.Helper()
	code, raw := env.doAPI(t, http.MethodPost, "/api/hebi8/inbox/ack", req, nil)
	var resp protocol.Hebi8InboxAckResponse
	if code != http.StatusOK || json.Unmarshal(raw, &resp) != nil || resp.UnreadCount != unread {
		t.Fatalf("ack %+v, want %d unread, got %d: %s", req, unread, code, raw)
	}
	if got := env.peek(t); !slices.Equal(got, remaining) {
		t.Errorf("after %+v, bus feed = %v, want %v", req, got, remaining)
	}
	return resp
}

func (env inboxCursor) peek(t *testing.T) []int64 {
	t.Helper()
	code, raw := env.doAPI(t, http.MethodPost, "/api/v1/bus/news", map[string]any{
		"mailbox_id": env.mailbox, "topic_id": "hebi8:inbox", "peek": true, "limit": 100,
	}, nil)
	var news struct {
		Items []struct {
			Payload struct {
				Seq int64 `json:"event_seq"`
			} `json:"payload"`
		} `json:"items"`
	}
	if code != http.StatusOK || json.Unmarshal(raw, &news) != nil {
		t.Fatalf("peek = %d: %s", code, raw)
	}
	var got []int64
	for _, item := range news.Items {
		got = append(got, item.Payload.Seq)
	}
	return got
}

func TestHebi8InboxInterleavedPartialAck(t *testing.T) {
	t.Parallel()
	env := setupInboxCursor(t)
	ctx := t.Context()
	a, b := env.create(t, "A", 103), env.create(t, "B", 104)
	env.ingest(t, a, 101)
	env.ingest(t, b, 102)
	env.ingest(t, a, 103)
	env.ingest(t, b, 104)
	// B's newest update is later than A's, but its first unread update precedes A's.
	env.ack(t, protocol.Hebi8InboxAckRequest{TaskIDs: []string{a}, UpToSeq: 103}, 1, 102, 103, 104)
	env.ack(t, protocol.Hebi8InboxAckRequest{TaskIDs: []string{b}, UpToSeq: 102}, 1, 104)

	snapshot, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil || snapshot.MaxEventSeq != 104 {
		t.Fatalf("snapshot: %+v, %v", snapshot, err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE human_participated_tasks SET last_event_seq=105 WHERE task_id=?`, a); err != nil {
		t.Fatal(err)
	}
	env.ingest(t, a, 105)
	env.ack(t, protocol.Hebi8InboxAckRequest{UpToSeq: snapshot.MaxEventSeq}, 1, 105)
	inbox, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil || len(inbox.Items) != 1 || inbox.Items[0].TaskID != a || inbox.Items[0].LastEventSeq != 105 {
		t.Fatalf("H+1 missing: %+v, %v", inbox, err)
	}
	env.ack(t, protocol.Hebi8InboxAckRequest{TaskIDs: []string{a}, UpToSeq: 105}, 0)
}

func TestHebi8InboxBatchAckReleasesPreviouslyAcknowledgedRow(t *testing.T) {
	t.Parallel()
	env := setupInboxCursor(t)
	first, later, newest := env.create(t, "First", 106), env.create(t, "Later", 107), env.create(t, "Newest", 108)
	env.ingest(t, first, 106)
	env.ingest(t, later, 107)
	env.ingest(t, newest, 108)
	env.ack(t, protocol.Hebi8InboxAckRequest{TaskIDs: []string{later}, UpToSeq: 107}, 2, 106, 107, 108)
	if resp := env.ack(t, protocol.Hebi8InboxAckRequest{UpToSeq: 106}, 1, 108); resp.UpToSeq != 107 {
		t.Errorf("scan limit = %d, want the prior row ACK at 107", resp.UpToSeq)
	}
	env.ack(t, protocol.Hebi8InboxAckRequest{TaskIDs: []string{newest}, UpToSeq: 108}, 0)
}

func TestHebi8InboxRetiresArchivedAndDeletedItemsButKeepsUnreadTask(t *testing.T) {
	t.Parallel()
	env := setupInboxCursor(t)
	ctx := t.Context()
	// An archive and a deletion retire two unacknowledged items. An active task
	// at watermark zero must still block the following acknowledged item.
	archived, deleted := env.create(t, "Archived", 109), env.create(t, "Deleted", 110)
	zero, last := env.create(t, "Zero", 111), env.create(t, "Last", 112)
	env.ingest(t, archived, 109)
	env.ingest(t, deleted, 110)
	env.ingest(t, zero, 111)
	env.ingest(t, last, 112)
	if _, _, err := env.st.ArchiveTask(ctx, archived, "human"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := env.st.DeleteTask(ctx, deleted, "human"); err != nil {
		t.Fatal(err)
	}
	env.ack(t, protocol.Hebi8InboxAckRequest{TaskIDs: []string{last}, UpToSeq: 112}, 1, 111, 112)
	env.ack(t, protocol.Hebi8InboxAckRequest{TaskIDs: []string{zero}, UpToSeq: 111}, 0)
	if _, _, err := env.st.UnarchiveTask(ctx, archived, "human"); err != nil {
		t.Fatal(err)
	}
	restored, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil || len(restored.Items) != 1 || restored.Items[0].TaskID != archived || restored.Items[0].Hebi8AckSeq != 0 {
		t.Fatalf("retiring a mirror item must not ACK its archived task: %+v, %v", restored, err)
	}
	env.ack(t, protocol.Hebi8InboxAckRequest{UpToSeq: 109}, 0)
}

func TestHebi8InboxAckAcrossPagesRetainsNewerEntries(t *testing.T) {
	t.Parallel()
	env := setupInboxCursor(t)
	task := env.create(t, "Many events", 10135)
	for seq := int64(10001); seq <= 10135; seq++ {
		env.ingest(t, task, seq)
	}
	// The first 125 items span two daemon pages. All ten newer items stay unread.
	env.ack(t, protocol.Hebi8InboxAckRequest{UpToSeq: 10125}, 1,
		10126, 10127, 10128, 10129, 10130, 10131, 10132, 10133, 10134, 10135)
}

func TestHebi8InboxAckNewerTaskBeforeOlderDrainsBothMirrors(t *testing.T) {
	t.Parallel()
	env := setupInboxCursor(t)
	col := newDispatchCollector(env.busHubTestEnv)
	finish := func(title string) string {
		t.Helper()
		code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Title: title, Goal: title, Adapter: protocol.AdapterAgy,
		}, nil)
		var created protocol.CreateTaskResponse
		if code != http.StatusCreated || json.Unmarshal(raw, &created) != nil {
			t.Fatalf("create task = %d: %s", code, raw)
		}
		id := created.Task.TaskID
		df := col.waitTask(t, id, 5*time.Second)
		finishAttemptWithReply(t, env.busHubTestEnv, df, "prov_"+id, title+" finished", protocol.AttemptSucceeded)
		return id
	}
	older, newer := finish("Older"), finish("Newer")
	waitForCondition(t, 5*time.Second, "both task updates mirrored in the participation inbox", func() bool {
		inbox, err := env.st.ListHebi8Inbox(t.Context(), true)
		return err == nil && len(inbox.Items) == 2 && len(env.peek(t)) >= 2
	})
	before := env.peek(t)
	env.ack(t, protocol.Hebi8InboxAckRequest{TaskIDs: []string{newer}}, 1, before...)
	env.ack(t, protocol.Hebi8InboxAckRequest{TaskIDs: []string{older}}, 0)
}

func TestHebi8InboxCursorSkipsMalformedPayloadAndHonorsWatermarks(t *testing.T) {
	t.Parallel()
	env := setupInboxCursor(t)
	a, b := env.create(t, "TaskA", 201), env.create(t, "TaskB", 202)

	// Inject a poison feed item with empty task_id / zero event_seq ahead of valid items.
	code, raw := env.doAPI(t, http.MethodPost, "/api/v1/bus/ingest", map[string]any{
		"topic_id": "hebi8:inbox", "topic_kind": "custom", "suppress_wake": true,
		"dedup_key": "malformed-head", "title": "Corrupt",
		"payload": map[string]any{"task_id": "", "event_seq": 0},
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("ingest malformed = %d: %s", code, raw)
	}
	env.ingest(t, a, 201)
	env.ingest(t, b, 202)

	// Acknowledge newer task B (202) first, then older task A with explicit lower UpToSeq=201:
	// cursor must skip the poison item AND advance past both 201 and already-watermarked 202!
	env.ack(t, protocol.Hebi8InboxAckRequest{TaskIDs: []string{b}, UpToSeq: 202}, 1, 201, 202)
	env.ack(t, protocol.Hebi8InboxAckRequest{TaskIDs: []string{a}, UpToSeq: 201}, 0)
}

func TestBlockedQueueRouteAppearsInHebi8Inbox(t *testing.T) {
	t.Parallel()
	env := setupInboxCursor(t)
	col := newDispatchCollector(env.busHubTestEnv)
	ctx := t.Context()
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Queue Blocked Task",
		Goal:    "Run turn 1",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var qTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &qTask)
	dfQ1 := col.waitTask(t, qTask.Task.TaskID, 5*time.Second)
	sendAttemptRunningOnly(t, env.busHubTestEnv, dfQ1, 1)

	// Queue followup and poison its route_json to an unknown machine so consumeAndDispatchNextPendingInput blocks.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+qTask.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Followup on missing machine",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("queue followup = %d: %s", code, string(raw))
	}
	var qResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(raw, &qResp)
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE task_pending_inputs SET route_json = '{"machineId":"ghost-machine-missing"}' WHERE input_id = ?
	`, qResp.PendingInputID); err != nil {
		t.Fatalf("poison pending input route: %v", err)
	}

	// Finish turn 1 -> auto queue drain hits route error -> RecordPendingQueueBlocked + busd hebi8:inbox mirror!
	finishRunningAttemptWithReply(t, env.busHubTestEnv, dfQ1, 2, "Turn 1 done", protocol.AttemptSucceeded)

	waitForCondition(t, 5*time.Second, "queue blocked event mirrored to busd hebi8:inbox", func() bool {
		c, r := env.doAPI(t, http.MethodPost, "/api/v1/bus/news", map[string]any{
			"mailbox_id": env.mailbox,
			"topic_id":   "hebi8:inbox",
			"limit":      50,
			"peek":       true,
		}, nil)
		if c != http.StatusOK {
			return false
		}
		var nr struct {
			Items []struct {
				Payload map[string]any `json:"payload"`
			} `json:"items"`
		}
		if json.Unmarshal(r, &nr) != nil {
			return false
		}
		for _, it := range nr.Items {
			if it.Payload["task_id"] == qTask.Task.TaskID && it.Payload["event_kind"] == string(protocol.EventQueueUpdated) {
				return true
			}
		}
		return false
	})
}
