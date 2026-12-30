package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
)

func TestMCPParitySchemaAndForwarding(t *testing.T) {
	ctx := context.Background()
	st, cli, cleanup := setupMCPTestEnv(t)
	defer cleanup()

	// 1. Verify ToolDefinitions schema exposes all parity fields.
	defs := make(map[string]map[string]any, 4)
	for _, d := range ToolDefinitions() {
		props, _ := d.InputSchema["properties"].(map[string]any)
		defs[d.Name] = props
	}
	for tool, fields := range map[string][]string{
		"bus_read":      {"msg_id"},
		"bus_say":       {"claim_check", "meta"},
		"bus_subscribe": {"url", "severity", "meta", "idempotency_key"},
	} {
		props := defs[tool]
		for _, f := range fields {
			if _, ok := props[f]; !ok {
				t.Fatalf("tool %s missing schema property %q", tool, f)
			}
		}
	}

	alphaSrv, err := New(cli, "task:alpha", nil)
	if err != nil {
		t.Fatalf("new alpha mcp server: %v", err)
	}
	betaSrv, err := New(cli, "task:beta", nil)
	if err != nil {
		t.Fatalf("new beta mcp server: %v", err)
	}

	// 2. bus_say with claim_check + meta -> persisted in busd message meta; invalid meta rejected.
	sayReq := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"task:beta","body":"artifact ready","claim_check":{"delivery_id":"dlv_42","ref":"orbit://dlv/42"},"meta":{"stage":"build","round":2}}}}`
	badMetaReq := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"task:beta","body":"bad","meta":123}}}`
	// 3. bus_subscribe(post_topic) with url + severity -> persisted in feed item.
	subReq := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"bus_subscribe","arguments":{"action":"subscribe","topic_id":"board:parity","wake_mode":"never"}}}`
	postReq := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"bus_subscribe","arguments":{"action":"post_topic","topic_id":"board:parity","title":"Release alert","summary":"v1.2 failed","url":"https://ci.example.com/run/9","severity":"urgent","dedup_key":"rel-9"}}}`
	newsReq := `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"bus_news","arguments":{"topic_id":"board:parity"}}}`
	// 4. bus_subscribe(cron) with meta + idempotency_key -> persisted & deduplicated on retry.
	cronReq1 := `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"bus_subscribe","arguments":{"action":"cron","delay_sec":60,"body":"nightly check","meta":{"adapter":"agy","title":"Nightly"},"idempotency_key":"cron-parity-1"}}}`
	cronReq2 := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"bus_subscribe","arguments":{"action":"cron","delay_sec":60,"body":"nightly check","meta":{"adapter":"agy","title":"Nightly"},"idempotency_key":"cron-parity-1"}}}`

	resps := runMCPSequence(t, alphaSrv, []string{sayReq, badMetaReq, subReq, postReq, newsReq, cronReq1, cronReq2}, false)
	if len(resps) != 7 {
		t.Fatalf("expected 7 responses, got %d", len(resps))
	}

	sayText, isErr := extractToolText(t, resps[0])
	if isErr {
		t.Fatalf("bus_say failed: %s", sayText)
	}
	var sayResp model.SayResponse
	if err := json.Unmarshal([]byte(sayText), &sayResp); err != nil {
		t.Fatalf("decode sayResp: %v (%s)", err, sayText)
	}
	var sayMeta map[string]any
	if err := json.Unmarshal(sayResp.Message.Meta, &sayMeta); err != nil {
		t.Fatalf("decode say meta: %v (%s)", err, string(sayResp.Message.Meta))
	}
	cc, _ := sayMeta["claim_check"].(map[string]any)
	if sayMeta["stage"] != "build" || cc["delivery_id"] != "dlv_42" || cc["ref"] != "orbit://dlv/42" {
		t.Fatalf("unexpected bus_say persisted meta: %+v", sayMeta)
	}

	if _, isErr := extractToolText(t, resps[1]); !isErr {
		t.Fatal("expected non-object meta on bus_say to return isError=true")
	}

	newsText, isErr := extractToolText(t, resps[4])
	if isErr {
		t.Fatalf("bus_news failed: %s", newsText)
	}
	var newsResp model.PullNewsResponse
	if err := json.Unmarshal([]byte(newsText), &newsResp); err != nil || len(newsResp.Items) != 1 {
		t.Fatalf("expected 1 news item, got %+v err=%v", newsResp, err)
	}
	if newsResp.Items[0].URL != "https://ci.example.com/run/9" || newsResp.Items[0].Severity != model.SeverityUrgent {
		t.Fatalf("expected url & severity forwarded on post_topic, got %+v", newsResp.Items[0])
	}

	cronText1, isErr := extractToolText(t, resps[5])
	if isErr {
		t.Fatalf("cron #1 failed: %s", cronText1)
	}
	cronText2, isErr := extractToolText(t, resps[6])
	if isErr {
		t.Fatalf("cron #2 failed: %s", cronText2)
	}
	var c1, c2 model.CreateScheduleResponse
	_ = json.Unmarshal([]byte(cronText1), &c1)
	_ = json.Unmarshal([]byte(cronText2), &c2)
	if c1.Schedule.ScheduleID == "" || c1.Schedule.ScheduleID != c2.Schedule.ScheduleID {
		t.Fatalf("expected idempotency_key dedup on cron, got %q vs %q", c1.Schedule.ScheduleID, c2.Schedule.ScheduleID)
	}
	var schedMeta map[string]any
	if err := json.Unmarshal(c1.Schedule.Meta, &schedMeta); err != nil || schedMeta["adapter"] != "agy" || schedMeta["title"] != "Nightly" {
		t.Fatalf("expected meta forwarded on cron schedule, got %s", string(c1.Schedule.Meta))
	}

	// 5. Mark beta's message read, then fetch it explicitly by msg_id via bus_read!
	if _, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:beta", Limit: 10}); err != nil {
		t.Fatalf("mark beta message read: %v", err)
	}
	readByIDReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"bus_read","arguments":{"msg_id":%q}}}`, sayResp.Message.MsgID)
	betaResps := runMCPSequence(t, betaSrv, []string{readByIDReq}, false)
	if len(betaResps) != 1 {
		t.Fatalf("expected 1 beta response, got %d", len(betaResps))
	}
	readText, isErr := extractToolText(t, betaResps[0])
	if isErr {
		t.Fatalf("bus_read(msg_id) failed: %s", readText)
	}
	var readResp model.ReadMessagesResponse
	if err := json.Unmarshal([]byte(readText), &readResp); err != nil || len(readResp.Messages) != 1 {
		t.Fatalf("expected exact 1 message by msg_id, got %+v err=%v", readResp, err)
	}
	if readResp.Messages[0].MsgID != sayResp.Message.MsgID || readResp.Messages[0].Body != "artifact ready" {
		t.Fatalf("unexpected bus_read(msg_id) result: %+v", readResp.Messages[0])
	}
}
