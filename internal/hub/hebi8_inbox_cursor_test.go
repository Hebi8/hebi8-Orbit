package hub_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestHebi8InboxInterleavedPartialAck(t *testing.T) {
	env := setupMultiProjectBus(t)
	ctx := t.Context()
	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	var main protocol.Hebi8MainResponse
	if code != http.StatusOK || json.Unmarshal(raw, &main) != nil {
		t.Fatalf("main = %d: %s", code, raw)
	}
	create := func(title string, last int64) string {
		t.Helper()
		res, err := env.st.CreateTask(ctx, store.CreateTaskParams{ProjectID: "demo-app", Goal: title})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE human_participated_tasks SET last_event_seq=? WHERE task_id=?`, last, res.Task.TaskID); err != nil {
			t.Fatal(err)
		}
		return res.Task.TaskID
	}
	ingest := func(taskID string, seq int64) {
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
	ack := func(req protocol.Hebi8InboxAckRequest, unread int, remaining ...int64) protocol.Hebi8InboxAckResponse {
		t.Helper()
		code, raw := env.doAPI(t, http.MethodPost, "/api/hebi8/inbox/ack", req, nil)
		var resp protocol.Hebi8InboxAckResponse
		if code != http.StatusOK || json.Unmarshal(raw, &resp) != nil || resp.UnreadCount != unread {
			t.Fatalf("ack %+v, want %d unread, got %d: %s", req, unread, code, raw)
		}
		code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/news", map[string]any{
			"mailbox_id": "task:" + main.Task.TaskID, "topic_id": "hebi8:inbox", "peek": true,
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
		if !slices.Equal(got, remaining) {
			t.Errorf("after %+v, bus feed = %v, want %v", req, got, remaining)
		}
		return resp
	}

	a, b := create("A", 103), create("B", 104)
	ingest(a, 101)
	ingest(b, 102)
	ingest(a, 103)
	ingest(b, 104)
	// B's newest update is later than A's, but its first unread update precedes A's.
	ack(protocol.Hebi8InboxAckRequest{TaskIDs: []string{a}, UpToSeq: 103}, 1, 102, 103, 104)
	ack(protocol.Hebi8InboxAckRequest{TaskIDs: []string{b}, UpToSeq: 102}, 1, 104)

	snapshot, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil || snapshot.MaxEventSeq != 104 {
		t.Fatalf("snapshot: %+v, %v", snapshot, err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE human_participated_tasks SET last_event_seq=105 WHERE task_id=?`, a); err != nil {
		t.Fatal(err)
	}
	ingest(a, 105)
	ack(protocol.Hebi8InboxAckRequest{UpToSeq: snapshot.MaxEventSeq}, 1, 105)
	inbox, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil || len(inbox.Items) != 1 || inbox.Items[0].TaskID != a || inbox.Items[0].LastEventSeq != 105 {
		t.Fatalf("H+1 missing: %+v, %v", inbox, err)
	}
	ack(protocol.Hebi8InboxAckRequest{TaskIDs: []string{a}, UpToSeq: 105}, 0)

	// A batch at H can unblock a later row ACK even while another task has H+1.
	first, later, newest := create("First", 106), create("Later", 107), create("Newest", 108)
	ingest(first, 106)
	ingest(later, 107)
	ingest(newest, 108)
	ack(protocol.Hebi8InboxAckRequest{TaskIDs: []string{later}, UpToSeq: 107}, 2, 106, 107, 108)
	if resp := ack(protocol.Hebi8InboxAckRequest{UpToSeq: 106}, 1, 108); resp.UpToSeq != 107 {
		t.Errorf("scan limit = %d, want the prior row ACK at 107", resp.UpToSeq)
	}
	ack(protocol.Hebi8InboxAckRequest{TaskIDs: []string{newest}, UpToSeq: 108}, 0)

	// An archive and a deletion retire two unacknowledged items. An active task
	// at watermark zero must still block the following acknowledged item.
	archived, deleted := create("Archived", 109), create("Deleted", 110)
	zero, last := create("Zero", 111), create("Last", 112)
	ingest(archived, 109)
	ingest(deleted, 110)
	ingest(zero, 111)
	ingest(last, 112)
	if _, _, err := env.st.ArchiveTask(ctx, archived, "human"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := env.st.DeleteTask(ctx, deleted, "human"); err != nil {
		t.Fatal(err)
	}
	ack(protocol.Hebi8InboxAckRequest{TaskIDs: []string{last}, UpToSeq: 112}, 1, 111, 112)
	ack(protocol.Hebi8InboxAckRequest{TaskIDs: []string{zero}, UpToSeq: 111}, 0)
	if _, _, err := env.st.UnarchiveTask(ctx, archived, "human"); err != nil {
		t.Fatal(err)
	}
	restored, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil || len(restored.Items) != 1 || restored.Items[0].TaskID != archived || restored.Items[0].Hebi8AckSeq != 0 {
		t.Fatalf("retiring a mirror item must not ACK its archived task: %+v, %v", restored, err)
	}
	ack(protocol.Hebi8InboxAckRequest{UpToSeq: 109}, 0)
}
