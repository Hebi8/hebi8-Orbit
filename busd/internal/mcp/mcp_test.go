package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/client"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/server"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/store"
)

func setupMCPTestEnv(t *testing.T) (*store.Store, *client.Client, func()) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	const token = "mcp-test-token"
	srv := server.New(server.Options{
		Store:          st,
		HTTPListen:     "127.0.0.1:0",
		HTTPToken:      token,
		DisableBgLoops: true,
	})
	if err := srv.Start(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("start server: %v", err)
	}
	cli := client.New(client.Config{
		BaseURL: "http://" + srv.TCPAddr(),
		Token:   token,
		Timeout: 5 * time.Second,
	})
	cleanup := func() {
		shCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shCtx)
		_ = st.Close()
	}
	return st, cli, cleanup
}

func runMCPSequence(t *testing.T, srv *Server, reqs []string, contentLength bool) []jsonRPCResponse {
	t.Helper()
	var in bytes.Buffer
	for _, r := range reqs {
		if contentLength {
			fmt.Fprintf(&in, "Content-Length: %d\r\n\r\n%s", len(r), r)
		} else {
			in.WriteString(r + "\n")
		}
	}
	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), &in, &out); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}

	br := bufio.NewReader(&out)
	var resps []jsonRPCResponse
	for {
		raw, _, err := readFrame(br)
		if err != nil {
			break
		}
		var resp jsonRPCResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("unmarshal response %q: %v", string(raw), err)
		}
		resps = append(resps, resp)
	}
	return resps
}

func extractToolText(t *testing.T, resp jsonRPCResponse) (string, bool) {
	t.Helper()
	if resp.Error != nil {
		t.Fatalf("unexpected RPC error: %+v", resp.Error)
	}
	raw, _ := json.Marshal(resp.Result)
	var parsed struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed.Content) == 0 {
		t.Fatalf("invalid tool result: %s", string(raw))
	}
	return parsed.Content[0].Text, parsed.IsError
}

func TestMCPStrictFiveToolsAndBothFramings(t *testing.T) {
	_, cli, cleanup := setupMCPTestEnv(t)
	defer cleanup()

	srv, err := New(cli, "task:worker-1", nil)
	if err != nil {
		t.Fatalf("new mcp server: %v", err)
	}

	// Verify New rejects empty mailbox.
	if _, err := New(cli, "", nil); err == nil {
		t.Fatalf("expected error when mailboxID is empty")
	}

	reqs := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	}

	for _, framed := range []bool{false, true} {
		resps := runMCPSequence(t, srv, reqs, framed)
		if len(resps) != 2 {
			t.Fatalf("framed=%v: expected 2 responses, got %d", framed, len(resps))
		}
		raw, _ := json.Marshal(resps[1].Result)
		var listRes struct {
			Tools []ToolDef `json:"tools"`
		}
		if err := json.Unmarshal(raw, &listRes); err != nil {
			t.Fatalf("decode tools/list: %v", err)
		}
		if len(listRes.Tools) != 4 {
			t.Fatalf("expected strictly 4 tools, got %d", len(listRes.Tools))
		}
		wantNames := []string{"bus_say", "bus_read", "bus_news", "bus_subscribe"}
		wantReadOnly := map[string]bool{
			"bus_read": true,
			"bus_news": true,
		}
		var rawListRes struct {
			Tools []struct {
				Name        string          `json:"name"`
				Annotations map[string]bool `json:"annotations"`
				Meta        map[string]any  `json:"_meta"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(raw, &rawListRes); err != nil {
			t.Fatalf("decode raw tools/list: %v", err)
		}
		wantAlwaysLoad := map[string]bool{
			"bus_say":       true,
			"bus_read":      true,
			"bus_news":      true,
			"bus_subscribe": true,
		}
		for i, want := range wantNames {
			if listRes.Tools[i].Name != want {
				t.Fatalf("tool[%d]: got %q, want %q", i, listRes.Tools[i].Name, want)
			}
			ann := listRes.Tools[i].Annotations
			if ann == nil {
				t.Fatalf("tool %s missing annotations", want)
			}
			rawAnn := rawListRes.Tools[i].Annotations
			ro, hasRO := rawAnn["readOnlyHint"]
			destr, hasDestr := rawAnn["destructiveHint"]
			openW, hasOpenW := rawAnn["openWorldHint"]
			if !hasRO || !hasDestr || !hasOpenW {
				t.Fatalf("tool %s missing explicit annotation keys in JSON: %+v", want, rawAnn)
			}
			if ro != wantReadOnly[want] || destr || openW || ann.ReadOnlyHint != wantReadOnly[want] || ann.DestructiveHint || ann.OpenWorldHint {
				t.Fatalf("tool %s unexpected annotations: struct=%+v raw=%+v", want, ann, rawAnn)
			}
			rawMeta := rawListRes.Tools[i].Meta
			if wantAlwaysLoad[want] {
				if rawMeta == nil || rawMeta["antigravity/alwaysLoad"] != true {
					t.Fatalf("tool %s expected _meta[antigravity/alwaysLoad]=true, got %+v", want, rawMeta)
				}
			} else if rawMeta != nil {
				t.Fatalf("tool %s must omit _meta so it stays lazy in agy, got %+v", want, rawMeta)
			}
			props, _ := listRes.Tools[i].InputSchema["properties"].(map[string]any)
			if _, hasFrom := props["from"]; hasFrom {
				t.Fatalf("tool %s must NOT expose from parameter", want)
			}
			if _, hasFromID := props["from_mailbox_id"]; hasFromID {
				t.Fatalf("tool %s must NOT expose from_mailbox_id parameter", want)
			}
		}
		subDesc := strings.ToLower(listRes.Tools[3].Description)
		if !(strings.Index(subDesc, "webhook:") < strings.Index(subDesc, "add_rss") && strings.Index(subDesc, "add_rss") < strings.Index(subDesc, `action="cron"`)) {
			t.Fatalf("expected webhook -> rss -> cron priority in bus_subscribe description, got: %q", listRes.Tools[3].Description)
		}
	}
}

func TestMCPFiveToolsIdentityEnforcementAndUnreadPiggyback(t *testing.T) {
	ctx := context.Background()
	st, cli, cleanup := setupMCPTestEnv(t)
	defer cleanup()

	// Local test RSS server for bus_subscribe(action="add_rss").
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<rss version="2.0"><channel><title>Test</title></channel></rss>`))
	}))
	defer feedSrv.Close()

	// Seed an unread direct message addressed to task:alpha so piggyback activates.
	_, err := st.SendDirectMessage(ctx, model.SayRequest{
		ToMailboxID:   "task:alpha",
		FromMailboxID: "user",
		Body:          "remember to check logs",
	})
	if err != nil {
		t.Fatalf("seed unread: %v", err)
	}

	// Also create a schedule owned by task:beta to verify task:alpha cannot cancel it.
	delay := 60
	betaSched, err := st.CreateSchedule(ctx, model.CreateScheduleRequest{
		OwnerMailboxID: "task:beta",
		TargetKind:     model.TargetKindDirect,
		TargetID:       "task:beta",
		RuleKind:       model.RuleKindOnce,
		DelaySec:       &delay,
		Body:           "beta private timer",
	})
	if err != nil {
		t.Fatalf("create beta sched: %v", err)
	}

	srv, err := New(cli, "task:alpha", nil)
	if err != nil {
		t.Fatalf("new mcp server: %v", err)
	}

	// 1. bus_say with attempted spoofed "from" & "from_mailbox_id": must send as task:alpha AND piggyback unread_direct=1!
	sayReq := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"task:beta","from":"spoofed","from_mailbox_id":"spoofed","body":"status update"}}}`
	// 2. bus_subscribe: subscribe + post_topic + add_rss + list (all piggyback unread_direct=1).
	subReq := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"bus_subscribe","arguments":{"action":"subscribe","topic_id":"board:g1","wake_mode":"never"}}}`
	postReq := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"bus_subscribe","arguments":{"action":"post_topic","topic_id":"board:g1","title":"Build ok","summary":"All tests green","dedup_key":"k1"}}}`
	rssReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"bus_subscribe","arguments":{"action":"add_rss","feed_url":"%s/feed.xml","poll_interval_sec":60}}}`, feedSrv.URL)
	// 3. bus_news: pulls posted item and piggybacks unread_direct=1.
	newsReq := `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"bus_news","arguments":{"topic_id":"board:g1"}}}`
	// 4. bus_subscribe(action="cron") creates owned schedule (inferring rule_kind="once") and hidden bus_schedule alias still works & forbids cancelling beta's schedule.
	subCronReq := `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"bus_subscribe","arguments":{"action":"cron","delay_sec":30,"body":"alpha unified reminder"}}}`
	subListReq := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"bus_subscribe","arguments":{"action":"list"}}}`
	schedCancelBeta := fmt.Sprintf(`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"bus_schedule","arguments":{"action":"cancel","schedule_id":"%s"}}}`, betaSched.ScheduleID)
	// 5. bus_read: reads unread direct message, marks read, and MUST NOT include unread_direct/unread_hint.
	readReq := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"bus_read","arguments":{"limit":10}}}`
	// 6. Subsequent bus_news after bus_read -> MUST NOT have unread_direct!
	newsAfterRead := `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"bus_news","arguments":{"topic_id":"board:g1"}}}`

	resps := runMCPSequence(t, srv, []string{
		sayReq, subReq, postReq, rssReq, newsReq, subCronReq, subListReq, schedCancelBeta,
	}, false)
	if len(resps) != 8 {
		t.Fatalf("expected 8 responses in phase 1, got %d", len(resps))
	}

	// Verify bus_say identity & piggyback.
	sayText, isErr := extractToolText(t, resps[0])
	if isErr {
		t.Fatalf("bus_say failed: %s", sayText)
	}
	var sayObj map[string]any
	if err := json.Unmarshal([]byte(sayText), &sayObj); err != nil {
		t.Fatalf("unmarshal bus_say: %v", err)
	}
	msgMap := sayObj["message"].(map[string]any)
	if msgMap["from_mailbox_id"] != "task:alpha" {
		t.Fatalf("expected bound sender task:alpha, got %v", msgMap["from_mailbox_id"])
	}
	if int(sayObj["unread_direct"].(float64)) != 1 || !strings.Contains(sayObj["unread_hint"].(string), "bus_read") {
		t.Fatalf("expected unread piggyback on bus_say, got %s", sayText)
	}

	// Verify piggyback did NOT increment notified_count (hook-check still sees new unread before bus_read!).
	hk, err := st.HookCheck(ctx, "task:alpha", true)
	if err != nil || hk.NewUnreadCount != 1 {
		t.Fatalf("expected piggyback peek to leave new_unread_count=1, got %+v err=%v", hk, err)
	}

	// Verify bus_subscribe (including cron & list) and bus_news all succeeded and piggybacked unread_direct=1.
	for _, idx := range []int{1, 2, 3, 4, 5, 6} {
		txt, isErr := extractToolText(t, resps[idx])
		if isErr {
			t.Fatalf("tool call #%d failed: %s", idx+1, txt)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(txt), &obj); err != nil {
			t.Fatalf("tool call #%d invalid json: %v", idx+1, err)
		}
		if int(obj["unread_direct"].(float64)) != 1 {
			t.Fatalf("tool call #%d missing unread_direct=1: %s", idx+1, txt)
		}
	}

	// Verify bus_subscribe(action="cron") inferred rule_kind="once" and returned schedule_id.
	cronText, _ := extractToolText(t, resps[5])
	var cronObj struct {
		Schedule model.Schedule `json:"schedule"`
	}
	if err := json.Unmarshal([]byte(cronText), &cronObj); err != nil || cronObj.Schedule.ScheduleID == "" || cronObj.Schedule.RuleKind != model.RuleKindOnce {
		t.Fatalf("unexpected bus_subscribe(cron) result: %s", cronText)
	}

	// Verify bus_subscribe(action="list") exposes sources.rss, subscriptions, and active schedules.
	listText, _ := extractToolText(t, resps[6])
	var listObj struct {
		Sources struct {
			RSS []model.RSSSource `json:"rss"`
		} `json:"sources"`
		Subscriptions []model.Subscription `json:"subscriptions"`
		Schedules     []model.Schedule     `json:"schedules"`
	}
	if err := json.Unmarshal([]byte(listText), &listObj); err != nil {
		t.Fatalf("unmarshal bus_subscribe(list): %v (%s)", err, listText)
	}
	if len(listObj.Sources.RSS) != 1 || len(listObj.Subscriptions) < 2 || len(listObj.Schedules) != 1 || listObj.Schedules[0].ScheduleID != cronObj.Schedule.ScheduleID {
		t.Fatalf("expected sources.rss=1, subscriptions>=2, schedules=1 in list output, got: %s", listText)
	}

	// Verify bus_news returned the posted board item.
	newsText, _ := extractToolText(t, resps[4])
	if !strings.Contains(newsText, "All tests green") {
		t.Fatalf("expected board item in bus_news output: %s", newsText)
	}

	// Verify cancelling beta's schedule via hidden bus_schedule alias is forbidden.
	cancelBetaText, isErr := extractToolText(t, resps[7])
	if !isErr || !strings.Contains(cancelBetaText, "403") {
		t.Fatalf("expected 403 forbidden cancelling another mailbox's schedule, got isErr=%v text=%s", isErr, cancelBetaText)
	}

	// Phase 2: cancel owned schedule via bus_subscribe(action="unsubscribe", schedule_id=...), read inbox, and verify bus_news has no piggyback.
	cancelOwnedReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"bus_subscribe","arguments":{"action":"unsubscribe","schedule_id":"%s"}}}`, cronObj.Schedule.ScheduleID)
	resps2 := runMCPSequence(t, srv, []string{cancelOwnedReq, readReq, newsAfterRead}, false)
	if len(resps2) != 3 {
		t.Fatalf("expected 3 responses in phase 2, got %d", len(resps2))
	}
	cancelOwnedText, isErr := extractToolText(t, resps2[0])
	if isErr || !strings.Contains(cancelOwnedText, `"cancelled"`) {
		t.Fatalf("expected bus_subscribe(unsubscribe, schedule_id) to cancel owned schedule, got isErr=%v text=%s", isErr, cancelOwnedText)
	}

	// Verify bus_read returned the message and did NOT attach unread_direct/unread_hint.
	readText, isErr := extractToolText(t, resps2[1])
	if isErr {
		t.Fatalf("bus_read failed: %s", readText)
	}
	var readObj map[string]any
	_ = json.Unmarshal([]byte(readText), &readObj)
	if _, hasPiggy := readObj["unread_direct"]; hasPiggy {
		t.Fatalf("bus_read must NOT attach unread_direct: %s", readText)
	}
	if !strings.Contains(readText, "remember to check logs") {
		t.Fatalf("expected unread message body in bus_read: %s", readText)
	}

	// Verify subsequent bus_news has NO unread_direct once read.
	newsAfterText, isErr := extractToolText(t, resps2[2])
	if isErr {
		t.Fatalf("bus_news after read failed: %s", newsAfterText)
	}
	var newsAfterObj map[string]any
	_ = json.Unmarshal([]byte(newsAfterText), &newsAfterObj)
	if _, hasPiggy := newsAfterObj["unread_direct"]; hasPiggy {
		t.Fatalf("expected no unread_direct after bus_read cleared inbox: %s", newsAfterText)
	}
}

func TestServeStdioExitsPromptlyOnCancelWithOpenStdin(t *testing.T) {
	_, cli, cleanup := setupMCPTestEnv(t)
	defer cleanup()

	srv, err := New(cli, "task:cancel-test", nil)
	if err != nil {
		t.Fatalf("new mcp server: %v", err)
	}

	pr, pw := io.Pipe()
	defer pw.Close()
	defer pr.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var out bytes.Buffer
	go func() {
		done <- srv.ServeStdio(ctx, pr, &out)
	}()

	time.Sleep(20 * time.Millisecond)
	start := time.Now()
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected nil error on ctx cancel, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Fatalf("expected ServeStdio to exit within 100ms on cancel with open stdin, took %v", elapsed)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("ServeStdio blocked on open stdin after ctx cancellation")
	}
}
