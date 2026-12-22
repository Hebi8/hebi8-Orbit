package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestTaskAnchorWriteAPIs(t *testing.T) {
	t.Parallel()
	_, db, ts := setupProjectHub(t, t.TempDir())
	create := ts.URL + "/api/projects/_scratch/tasks"
	request := protocol.CreateTaskRequest{
		Goal: "Attach sources", Adapter: protocol.AdapterManual,
		Sources: []protocol.CreateTaskSourceInput{
			{Kind: "h8s", URIOrRef: " note://example ", Label: "  "},
			{Kind: "h8c", URIOrRef: " h8c://mac-node/agent:session:1#id42 ", Label: "  Transcript "},
		},
	}
	resp, body := doJSONReq(t, http.MethodPost, create, request, nil)
	var task protocol.CreateTaskResponse
	if resp.StatusCode != 201 || json.Unmarshal(body, &task) != nil || len(task.Sources) != 2 ||
		task.Sources[0].Label != "note://example" || task.Sources[0].URIOrRef != task.Sources[0].Label ||
		task.Sources[1].Label != "Transcript" || task.Sources[1].URIOrRef != "h8c://mac-node/agent:session:1#id42" {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	sources := ts.URL + "/api/tasks/" + task.Task.TaskID + "/sources"
	for _, in := range []protocol.CreateTaskSourceInput{
		{Kind: "h8s", URIOrRef: " decision_1 "},
		{Kind: "h8c", URIOrRef: "h8c://hub-node/agent:session:2#id0"},
		{Kind: "file", URIOrRef: " path with spaces "},
		{Kind: "link", URIOrRef: "https://example.com"},
	} {
		resp, body = doJSONReq(t, http.MethodPost, sources, in, nil)
		var src protocol.TaskSource
		if resp.StatusCode != 201 || json.Unmarshal(body, &src) != nil || src.Label != strings.TrimSpace(in.URIOrRef) || src.URIOrRef != src.Label {
			t.Fatalf("attach %q: %d %s", in.URIOrRef, resp.StatusCode, body)
		}
	}
	for kind, refs := range map[protocol.TaskSourceKind][]string{
		"nmem": {"nmem://mem/1"}, "unknown": {"ref"}, "file": {" \t"}, "link": {""},
		"h8s": {"note://", "note://a b", "a\u3000b", "h8c://wrong/ref#id1"},
		"h8c": {"h8c:///session#id1", "h8c://node/#id1", "h8c://node/session#id", "h8c://node/session#id-1", "h8c://node/session#id2x", "h8c://node/a b#id1", "node/a#id1"},
	} {
		for _, ref := range refs {
			in := protocol.CreateTaskSourceInput{Kind: kind, URIOrRef: ref}
			request.Sources = []protocol.CreateTaskSourceInput{{Kind: "link", URIOrRef: "test"}, in}
			for endpoint, payload := range map[string]any{create: request, sources: in} {
				resp, body = doJSONReq(t, http.MethodPost, endpoint, payload, nil)
				if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "ERR_INVALID_INPUT") {
					t.Fatalf("%s accepted %+v: %d %s", endpoint, in, resp.StatusCode, body)
				}
			}
		}
	}
	var count int
	if err := db.ReadDB().QueryRow(`SELECT COUNT(*) FROM task_sources`).Scan(&count); err != nil || count != 6 {
		t.Fatalf("partial source writes: %d %v", count, err)
	}
	if _, err := db.WriteDB().Exec(`INSERT INTO task_sources VALUES ('old', ?, '_scratch', 'nmem', 'Old', 'nmem://mem/1', 1)`, task.Task.TaskID); err != nil {
		t.Fatal(err)
	}
	resp, _ = doJSONReq(t, http.MethodDelete, sources+"/old", nil, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("deleted historical source: %d", resp.StatusCode)
	}
	resp, body = doJSONReq(t, http.MethodGet, sources, nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "nmem://mem/1") {
		t.Fatalf("historical source not readable: %s", body)
	}
}

func TestArchivedLatestMachineBeforeLimit(t *testing.T) {
	t.Parallel()
	_, db, ts, _ := setupSubsessionHub(t)
	// The oldest top-level task moved to a different machine. One task never ran.
	if _, err := db.WriteDB().Exec(`
		INSERT INTO machines(machine_id,transport_mode,status,capabilities_json,updated_at)
			VALUES ('aux-node','remote_ws','offline','[]',1);
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<201)
		INSERT INTO tasks (task_id,project_id,title,goal,required_capability,state,created_by,created_at,updated_at,archived_at)
			SELECT 'arch-'||n, CASE WHEN n=2 THEN '_scratch' ELSE 'demo-app' END, 'Task '||n, 'archived', 'primary-dev','done','human',n,n,n FROM seq;
		INSERT INTO tasks (task_id,project_id,title,goal,required_capability,state,created_by,created_at,updated_at,archived_at,parent_task_id)
			VALUES ('arch-child','demo-app','Child','archived','primary-dev','done','human',1,1,1,'arch-3');
		INSERT INTO attempts (attempt_id,task_id,project_id,attempt_no,machine_id,adapter,trigger_kind,state,lease_token,lease_expires_at,started_at)
			SELECT 'first-'||task_id,task_id,project_id,1,'hub-node','agy','initial','succeeded','lease',0,1
			FROM tasks WHERE task_id LIKE 'arch-%' AND task_id != 'arch-2';
		INSERT INTO attempts (attempt_id,task_id,project_id,attempt_no,machine_id,adapter,trigger_kind,state,lease_token,lease_expires_at,started_at)
			VALUES ('next','arch-1','demo-app',2,'aux-node','agy','followup','succeeded','lease',0,1);
	`); err != nil {
		t.Fatal(err)
	}
	list := func(filter string) protocol.ListTasksResponse {
		t.Helper()
		resp, body := doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks?archived=only&topLevelOnly=1&limit=200"+filter, nil, nil)
		var result protocol.ListTasksResponse
		if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &result) != nil {
			t.Fatalf("list %s: %d %s", filter, resp.StatusCode, body)
		}
		return result
	}
	all := list("")
	if len(all.Tasks) != 200 || all.Tasks[199].TaskID != "arch-2" || all.TotalCount != 201 {
		t.Fatal("expected 200 rows ending with the task without attempts")
	}
	filtered := list("&machineId=aux-node&projectId=demo-app&q=archived")
	if len(filtered.Tasks) != 1 || filtered.Tasks[0].TaskID != "arch-1" || filtered.TotalCount != 201 ||
		filtered.ProjectCounts["demo-app"] != 200 || filtered.ProjectCounts["_scratch"] != 1 ||
		filtered.MachineCounts["hub-node"] != 199 || filtered.MachineCounts["aux-node"] != 1 {
		t.Fatalf("wrong machine window or counts: %+v", filtered)
	}
	if len(list("&machineId=hub-node").Tasks) != 199 || len(list("&machineId=aux-node&projectId=_scratch").Tasks) != 0 {
		t.Fatal("unexpected old attempt or task without an attempt")
	}
	for _, op := range []string{"unarchive", "archive"} {
		resp, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/arch-1/"+op, nil, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", op, resp.StatusCode, body)
		}
		want := 0
		if op == "archive" {
			want = 1
		}
		got := list("&machineId=aux-node")
		if got.TotalCount != 200+want || got.MachineCounts["aux-node"] != want || len(got.Tasks) != want {
			t.Fatalf("stale counts after %s: %+v", op, got)
		}
	}
}

func TestRunnerSpoolMachineEndpoints(t *testing.T) {
	t.Parallel()
	_, db, ts, token := setupSubsessionHub(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	read := func(path string) *protocol.RunnerSpoolView {
		t.Helper()
		resp, body := doJSONReq(t, http.MethodGet, ts.URL+"/api/"+path, nil, nil)
		var data protocol.ListMachinesResponse
		if resp.StatusCode != 200 || json.Unmarshal(body, &data) != nil {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, body)
		}
		var local *protocol.MachineView
		for i := range data.Machines {
			m := &data.Machines[i]
			if m.MachineID == "hub-node" {
				local = m
			} else if m.TransportMode == protocol.TransportSSHOutbound && m.Spool != nil {
				t.Fatalf("SSH-only route has Runner telemetry: %+v", m)
			}
		}
		if local == nil {
			t.Fatal("local runner missing")
		}
		return local.Spool
	}
	if read("machines") != nil {
		t.Fatal("unreported counts must not read as zero")
	}
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner?machineId=hub-node"
	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+token)
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: headers})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	zero := 0
	sendRunnerJSON(t, ctx, conn, protocol.RunnerHelloFrame{
		Type: protocol.RunnerMsgHello, ProtocolVersion: 1, MachineID: "hub-node", RunnerInstanceID: "one",
		BusSpoolPending: &zero, OutboxPending: &zero,
	})
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatal(err)
	}
	conn.CloseRead(ctx)
	spool := read("bootstrap")
	if spool == nil || spool.MachineID != "hub-node" || !spool.Connected || spool.SampledAt == nil ||
		spool.OutboxPending == nil || *spool.OutboxPending != 0 || spool.BusSpoolPending == nil || *spool.BusSpoolPending != 0 {
		t.Fatalf("hello omitted true zero: %+v", spool)
	}
	bus, outbox := 2, 3
	sendRunnerJSON(t, ctx, conn, protocol.RunnerHeartbeatFrame{
		Type: protocol.RunnerMsgHeartbeat, MachineID: "hub-node", RunnerInstanceID: "one",
		BusSpoolPending: &bus, OutboxPending: &outbox,
	})
	waitForCondition(t, 3*time.Second, "pending heartbeat", func() bool {
		spool = read("machines")
		return spool != nil && spool.Connected && spool.OutboxPending != nil && *spool.OutboxPending == 3 &&
			spool.BusSpoolPending != nil && *spool.BusSpoolPending == 2
	})
	_ = conn.Close(websocket.StatusNormalClosure, "offline")
	waitForCondition(t, 3*time.Second, "offline sample", func() bool {
		offline := read("bootstrap")
		return offline != nil && !offline.Connected && offline.SampledAt != nil && *offline.SampledAt == *spool.SampledAt &&
			offline.OutboxPending != nil && *offline.OutboxPending == outbox
	})
	other := dialTestRunnerWS(t, ctx, wsURL, "hub-node", "two", token)
	defer other.CloseNow()
	if read("machines") != nil {
		t.Fatal("old sample survived replacement")
	}

	// Both internal attempts are newer, but only the business attempt can require verification.
	if _, err := db.WriteDB().Exec(`
		INSERT INTO tasks (task_id,project_id,title,goal,required_capability,state,created_by,created_at,updated_at)
			VALUES ('verify','demo-app','Verify','Check approval','primary-dev','done','human',1,1);
		INSERT INTO attempts (attempt_id,task_id,project_id,attempt_no,machine_id,adapter,trigger_kind,state,lease_token,lease_expires_at,started_at)
			VALUES ('biz','verify','demo-app',1,'hub-node','agy','initial','needs_verification','lease',0,1),
			       ('seal','verify','demo-app',2,'hub-node','agy','rollover_seal','needs_verification','lease',0,2),
			       ('renew','verify','demo-app',3,'hub-node','agy','rollover_renew','needs_verification','lease',0,3);
		INSERT INTO approvals (approval_id,project_id,task_id,attempt_id,kind,action_name,target_env,input_sha,payload_json,
			payload_sha256,options_json,requested_by,state,expires_at,created_at)
			SELECT 'ap-'||attempt_id,project_id,task_id,attempt_id,'acp_tool_permission','test','','','{}',
				'example','[]','agent','uncertain',0,1 FROM attempts WHERE task_id='verify';
	`); err != nil {
		t.Fatal(err)
	}
	spool = read("machines")
	if spool == nil || spool.UncertainApprovalCount != 1 || spool.SampledAt != nil || spool.OutboxPending != nil || !spool.Connected {
		t.Fatalf("expected approval without a sample: %+v", spool)
	}
	sendRunnerJSON(t, ctx, other, protocol.RunnerHeartbeatFrame{
		Type: protocol.RunnerMsgHeartbeat, MachineID: "hub-node", RunnerInstanceID: "two",
		BusSpoolPending: &zero, OutboxPending: &zero,
	})
	waitForCondition(t, 3*time.Second, "approval independent of zero queues", func() bool {
		s := read("bootstrap")
		return s != nil && s.UncertainApprovalCount == 1 && s.OutboxPending != nil && *s.OutboxPending == 0
	})
	for _, step := range []struct {
		sql  string
		want int
	}{
		{`UPDATE tasks SET archived_at=4 WHERE task_id='verify'`, 0},
		{`UPDATE tasks SET archived_at=NULL WHERE task_id='verify'`, 1},
		{`UPDATE attempts SET state='succeeded' WHERE attempt_id='biz'`, 0},
		{`UPDATE attempts SET state='needs_verification' WHERE attempt_id='biz'`, 1},
		{`UPDATE approvals SET state='expired' WHERE attempt_id='biz'`, 0},
		{`UPDATE approvals SET state='uncertain' WHERE attempt_id='biz'`, 1},
		{`INSERT INTO attempts (attempt_id,task_id,project_id,attempt_no,machine_id,adapter,trigger_kind,state,lease_token,lease_expires_at,started_at)
			VALUES ('follow','verify','demo-app',4,'hub-node','agy','followup','succeeded','lease',0,4)`, 0},
	} {
		if _, err := db.WriteDB().Exec(step.sql); err != nil {
			t.Fatal(err)
		}
		if got := read("machines"); got == nil || got.UncertainApprovalCount != step.want {
			t.Fatalf("%s: expected %d, got %+v", step.sql, step.want, got)
		}
	}
}
