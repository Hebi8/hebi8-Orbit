package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/testutil"
)

func TestMCPServer_EndToEnd5ToolsAndSocketRoundtrip(t *testing.T) {
	tmp := testutil.TempDir(t)
	sockPath := filepath.Join(tmp, "runner.sock")

	var mu sync.Mutex
	seenCalls := map[string]map[string]any{}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	})

	mux := http.NewServeMux()
	for _, action := range []string{
		"spawn", "list", "send", "read", "cancel",
		"bus-say", "bus-read", "bus-news", "bus-subscribe", "bus-schedule",
	} {
		act := action
		mux.HandleFunc("/delegate/"+act, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Orbit-Delegate-Token") != "tok-secret-123" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			seenCalls[act] = body
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":     true,
				"action": act,
				"echo":   body,
			})
		})
	}
	httpSrv := &http.Server{Handler: mux}
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() { _ = httpSrv.Close() })

	backend := NewSocketBackend(sockPath, "tok-secret-123")
	var stderrBuf bytes.Buffer
	srv := New(backend, &stderrBuf)

	requests := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"orbit_spawn_child","arguments":{"goal":"Build parser","title":"Parser","role":"backend","project_id":"demo-app","adapter":"codex","model":"gpt-x","use_worktree":true,"notify_parent":true,"settle_policy":"barrier","barrier_group":"grp-1","after_task_id":"tsk_prev","review_gate":{"adapter":"claude","model":"opus","effort":"high","rubric":"Strict tests","max_rounds":2,"allowed_files":["internal/hub/**","cmd/h8o/child.go"],"closed_decisions":["Zero new SQLite tables"],"arbiter":{"adapter":"agy","model":"carbon","effort":"high"}}}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"orbit_list_children","arguments":{"include_targets":true}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"orbit_send_child","arguments":{"child_task_id":"tsk_c1","message":"Add tests","mode":"steer"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"orbit_read_child","arguments":{"child_task_id":"tsk_c1","limit":5}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"orbit_cancel_child","arguments":{"child_task_id":"tsk_c1","reason":"done"}}}`,
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","body":"Progress update","priority":"urgent","idempotency_key":"k1"}}}`,
		`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"bus_read","arguments":{"limit":15,"include_read":true,"msg_id":"msg_claim_42"}}}`,
		`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"bus_news","arguments":{"topic_id":"webhook:ci","limit":10,"peek":true}}}`,
		`{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"bus_subscribe","arguments":{"action":"subscribe","topic_id":"webhook:ci","wake_mode":"match","wake_filter":"failed"}}}`,
		`{"jsonrpc":"2.0","id":15,"method":"tools/call","params":{"name":"bus_schedule","arguments":{"action":"create","rule_kind":"once","delay_sec":30,"body":"Check deploy"}}}`,
		`{"jsonrpc":"2.0","id":16,"method":"tools/call","params":{"name":"orbit_spawn_child","arguments":{}}}`,
	}

	var stdoutBuf bytes.Buffer
	err = srv.ServeStdio(context.Background(), strings.NewReader(strings.Join(requests, "\n")+"\n"), &stdoutBuf)
	if err != nil {
		t.Fatalf("ServeStdio error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(stdoutBuf.String()), "\n")
	// 15 requests minus 1 notification = 14 responses
	if len(lines) != 14 {
		t.Fatalf("expected 14 JSON-RPC responses, got %d:\n%s", len(lines), stdoutBuf.String())
	}

	// Verify initialize (id=1)
	var initResp struct {
		ID     int            `json:"id"`
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &initResp); err != nil || initResp.ID != 1 {
		t.Fatalf("bad initialize response: %s", lines[0])
	}

	// Verify tools/list (id=3) has 9 tools (5 Orbit sub-session + 4 Session Bus tools; bus_schedule is a hidden alias)
	var listResp struct {
		ID     int `json:"id"`
		Result struct {
			Tools []mcpToolDef `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &listResp); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 9 {
		t.Fatalf("expected 9 tools, got %d", len(listResp.Result.Tools))
	}
	wantNames := []string{
		"orbit_spawn_child",
		"orbit_list_children",
		"orbit_send_child",
		"orbit_read_child",
		"orbit_cancel_child",
		"bus_say",
		"bus_read",
		"bus_news",
		"bus_subscribe",
	}
	wantReadOnly := map[string]bool{
		"orbit_list_children": true,
		"orbit_read_child":    true,
		"bus_read":            true,
		"bus_news":            true,
	}
	var rawListResp struct {
		Result struct {
			Tools []struct {
				Name        string          `json:"name"`
				Annotations map[string]bool `json:"annotations"`
				Meta        map[string]any  `json:"_meta"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &rawListResp); err != nil {
		t.Fatalf("decode raw tools/list: %v", err)
	}
	wantAlwaysLoad := map[string]bool{
		"orbit_spawn_child":   true,
		"orbit_list_children": true,
		"orbit_read_child":    true,
		"bus_say":             true,
		"bus_read":            true,
		"bus_news":            true,
		"bus_subscribe":       true,
	}
	for i, w := range wantNames {
		if listResp.Result.Tools[i].Name != w {
			t.Fatalf("tool[%d] = %q, want %q", i, listResp.Result.Tools[i].Name, w)
		}
		ann := listResp.Result.Tools[i].Annotations
		if ann == nil {
			t.Fatalf("tool %s missing annotations", w)
		}
		rawAnn := rawListResp.Result.Tools[i].Annotations
		ro, hasRO := rawAnn["readOnlyHint"]
		destr, hasDestr := rawAnn["destructiveHint"]
		openW, hasOpenW := rawAnn["openWorldHint"]
		if !hasRO || !hasDestr || !hasOpenW {
			t.Fatalf("tool %s missing explicit annotation keys in JSON: %+v", w, rawAnn)
		}
		if ro != wantReadOnly[w] || destr || openW || ann.ReadOnlyHint != wantReadOnly[w] || ann.DestructiveHint || ann.OpenWorldHint {
			t.Fatalf("tool %s unexpected annotations: struct=%+v raw=%+v", w, ann, rawAnn)
		}
		rawMeta := rawListResp.Result.Tools[i].Meta
		if wantAlwaysLoad[w] {
			if rawMeta == nil || rawMeta["antigravity/alwaysLoad"] != true {
				t.Fatalf("tool %s expected _meta[antigravity/alwaysLoad]=true, got %+v", w, rawMeta)
			}
		} else if rawMeta != nil {
			t.Fatalf("tool %s must omit _meta so it stays lazy in agy, got %+v", w, rawMeta)
		}
	}

	// Verify orbit_spawn_child adapter enums dynamically include all SessionAdapters (including opencode & pi).
	spawnProps, _ := listResp.Result.Tools[0].InputSchema["properties"].(map[string]any)
	rgProps, _ := spawnProps["review_gate"].(map[string]any)["properties"].(map[string]any)
	arbProps, _ := rgProps["arbiter"].(map[string]any)["properties"].(map[string]any)
	for label, field := range map[string]map[string]any{
		"adapter":                     spawnProps["adapter"].(map[string]any),
		"review_gate.adapter":         rgProps["adapter"].(map[string]any),
		"review_gate.arbiter.adapter": arbProps["adapter"].(map[string]any),
	} {
		rawEnum, _ := field["enum"].([]any)
		got := make([]string, len(rawEnum))
		for i, v := range rawEnum {
			got[i], _ = v.(string)
		}
		joined := "," + strings.Join(got, ",") + ","
		for _, wantAdp := range []string{"agy", "claude", "codex", "opencode", "pi"} {
			if !strings.Contains(joined, ","+wantAdp+",") {
				t.Fatalf("orbit_spawn_child %s enum missing %q: %v", label, wantAdp, got)
			}
		}
	}

	// Verify all 7 delegate actions reached the Unix socket with properly mapped fields
	mu.Lock()
	defer mu.Unlock()
	if seenCalls["spawn"]["goal"] != "Build parser" || seenCalls["spawn"]["projectId"] != "demo-app" || seenCalls["spawn"]["role"] != "backend" {
		t.Fatalf("unexpected spawn call payload: %+v", seenCalls["spawn"])
	}
	if seenCalls["spawn"]["settlePolicy"] != "barrier" || seenCalls["spawn"]["barrierGroup"] != "grp-1" || seenCalls["spawn"]["afterTaskId"] != "tsk_prev" {
		t.Fatalf("unexpected spawn orchestration fields: %+v", seenCalls["spawn"])
	}
	rg, _ := seenCalls["spawn"]["reviewGate"].(map[string]any)
	if rg == nil || rg["adapter"] != "claude" || rg["model"] != "opus" || rg["rubric"] != "Strict tests" || rg["maxRounds"] != float64(2) {
		t.Fatalf("unexpected reviewGate mapping: %+v", seenCalls["spawn"]["reviewGate"])
	}
	rgAllowed, _ := rg["allowedFiles"].([]any)
	rgClosed, _ := rg["closedDecisions"].([]any)
	rgArb, _ := rg["arbiter"].(map[string]any)
	if len(rgAllowed) != 2 || rgAllowed[0] != "internal/hub/**" || len(rgClosed) != 1 || rgClosed[0] != "Zero new SQLite tables" ||
		rgArb == nil || rgArb["adapter"] != "agy" || rgArb["model"] != "carbon" || rgArb["effort"] != "high" {
		t.Fatalf("unexpected reviewGate contract/arbiter mapping: %+v", rg)
	}
	if seenCalls["list"]["includeTargets"] != true {
		t.Fatalf("unexpected list call payload: %+v", seenCalls["list"])
	}
	if seenCalls["send"]["childTaskId"] != "tsk_c1" || seenCalls["send"]["mode"] != "steer" {
		t.Fatalf("unexpected send call payload: %+v", seenCalls["send"])
	}
	if seenCalls["read"]["childTaskId"] != "tsk_c1" || seenCalls["read"]["limit"] != float64(5) {
		t.Fatalf("unexpected read call payload: %+v", seenCalls["read"])
	}
	if seenCalls["cancel"]["childTaskId"] != "tsk_c1" || seenCalls["cancel"]["reason"] != "done" {
		t.Fatalf("unexpected cancel call payload: %+v", seenCalls["cancel"])
	}
	if seenCalls["bus-say"]["to"] != "user" || seenCalls["bus-say"]["body"] != "Progress update" || seenCalls["bus-say"]["priority"] != "urgent" {
		t.Fatalf("unexpected bus-say call payload: %+v", seenCalls["bus-say"])
	}
	if seenCalls["bus-read"]["limit"] != float64(15) || seenCalls["bus-read"]["include_read"] != true || seenCalls["bus-read"]["msg_id"] != "msg_claim_42" {
		t.Fatalf("unexpected bus-read call payload: %+v", seenCalls["bus-read"])
	}
	if seenCalls["bus-news"]["topic_id"] != "webhook:ci" || seenCalls["bus-news"]["limit"] != float64(10) || seenCalls["bus-news"]["peek"] != true {
		t.Fatalf("unexpected bus-news call payload: %+v", seenCalls["bus-news"])
	}
	if seenCalls["bus-subscribe"]["action"] != "subscribe" || seenCalls["bus-subscribe"]["topic_id"] != "webhook:ci" || seenCalls["bus-subscribe"]["wake_mode"] != "match" {
		t.Fatalf("unexpected bus-subscribe call payload: %+v", seenCalls["bus-subscribe"])
	}
	if seenCalls["bus-schedule"]["action"] != "create" || seenCalls["bus-schedule"]["rule_kind"] != "once" || seenCalls["bus-schedule"]["delay_sec"] != float64(30) {
		t.Fatalf("unexpected bus-schedule call payload: %+v", seenCalls["bus-schedule"])
	}

	// Verify id=16 (missing goal) returned isError=true without crashing
	var errToolResp struct {
		ID     int `json:"id"`
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[13]), &errToolResp); err != nil || !errToolResp.Result.IsError {
		t.Fatalf("expected isError=true for missing goal, got: %s", lines[13])
	}
}

func TestMCPServer_ContentLengthFraming(t *testing.T) {
	srv := New(nil, &bytes.Buffer{})
	msg := `{"jsonrpc":"2.0","id":42,"method":"ping"}`
	input := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(msg), msg)
	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio content-length error: %v", err)
	}
	if !strings.HasPrefix(out.String(), "Content-Length:") || !strings.Contains(out.String(), `"id":42`) {
		t.Fatalf("unexpected Content-Length output: %q", out.String())
	}
}

func TestMCPServer_FrameBoundsAndUnexpectedEOF(t *testing.T) {
	// 1. Oversize newline-delimited frame (> maxFrameBytes) must be rejected before unbounded allocation
	t.Run("oversize_line_rejected", func(t *testing.T) {
		big := `{"jsonrpc":"2.0","id":1,"method":"ping","pad":"` + strings.Repeat("a", maxFrameBytes+64) + "\"}\n"
		_, _, err := readFrame(bufio.NewReader(strings.NewReader(big)))
		if err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected oversize line error, got: %v", err)
		}
	})

	// 2. Oversize Content-Length (> maxFrameBytes) must be rejected BEFORE allocating buffer
	t.Run("oversize_content_length_rejected", func(t *testing.T) {
		input := fmt.Sprintf("Content-Length: %d\r\n\r\n{}", maxFrameBytes+1)
		_, _, err := readFrame(bufio.NewReader(strings.NewReader(input)))
		if err == nil || !strings.Contains(err.Error(), "invalid Content-Length") {
			t.Fatalf("expected invalid Content-Length error, got: %v", err)
		}
	})

	// 3. Zero Content-Length rejected
	t.Run("zero_content_length_rejected", func(t *testing.T) {
		_, _, err := readFrame(bufio.NewReader(strings.NewReader("Content-Length: 0\r\n\r\n")))
		if err == nil || !strings.Contains(err.Error(), "invalid Content-Length") {
			t.Fatalf("expected invalid Content-Length error for 0, got: %v", err)
		}
	})

	// 4. Oversize header block (> maxHeaderBytes) rejected
	t.Run("oversize_headers_rejected", func(t *testing.T) {
		hdr := "Content-Length: 2\r\nX-Pad: " + strings.Repeat("h", maxHeaderBytes+128) + "\r\n\r\n{}"
		_, _, err := readFrame(bufio.NewReader(strings.NewReader(hdr)))
		if err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected oversize header error, got: %v", err)
		}
	})

	// 5. Clean EOF at frame boundary returns io.EOF (ServeStdio exits cleanly with nil)
	t.Run("clean_eof_boundary", func(t *testing.T) {
		srv := New(nil, &bytes.Buffer{})
		var out bytes.Buffer
		if err := srv.ServeStdio(context.Background(), strings.NewReader("\n\n"), &out); err != nil {
			t.Fatalf("expected nil on clean EOF, got: %v", err)
		}
	})

	// 6. Mid-header EOF returns io.ErrUnexpectedEOF
	t.Run("mid_header_unexpected_eof", func(t *testing.T) {
		_, _, err := readFrame(bufio.NewReader(strings.NewReader("Content-Length: 10\r\nX-Foo: bar")))
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected io.ErrUnexpectedEOF mid-header, got: %v", err)
		}
	})

	// 7. Mid-body EOF returns io.ErrUnexpectedEOF (and ServeStdio propagates error instead of nil)
	t.Run("mid_body_unexpected_eof", func(t *testing.T) {
		srv := New(nil, &bytes.Buffer{})
		var out bytes.Buffer
		err := srv.ServeStdio(context.Background(), strings.NewReader("Content-Length: 50\r\n\r\n{\"jsonrpc\":\"2.0\""), &out)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected io.ErrUnexpectedEOF mid-body, got: %v", err)
		}
	})
}

type captureBackend struct {
	mu    sync.Mutex
	calls []struct {
		Action  string
		Payload map[string]any
	}
}

func (c *captureBackend) CallDelegate(_ context.Context, action string, payload map[string]any) ([]byte, error) {
	c.mu.Lock()
	c.calls = append(c.calls, struct {
		Action  string
		Payload map[string]any
	}{Action: action, Payload: payload})
	c.mu.Unlock()
	return json.Marshal(map[string]any{"ok": true, "action": action, "payload": payload})
}

func TestMCPServer_QueueControlsAndBusSayExtensions(t *testing.T) {
	if got := len(ToolDefinitions()); got != 9 {
		t.Fatalf("MCP tool budget invariant violated: got %d tools, want strictly 9", got)
	}
	cb := &captureBackend{}
	srv := New(cb, &bytes.Buffer{})

	reqs := []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"orbit_send_child","arguments":{"child_task_id":"tsk_c1","action":"list_queue"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"orbit_send_child","arguments":{"child_task_id":"tsk_c1","action":"withdraw","input_id":"inp_1"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"orbit_send_child","arguments":{"child_task_id":"tsk_c1","action":"replace","input_id":"inp_2","message":"Updated instructions"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"orbit_send_child","arguments":{"child_task_id":"tsk_c1","action":"withdraw"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"@all","body":"Heads up","wake":true,"claim_check":{"delivery_id":"dlv_1","artifact_path":"docs/spec.md"}}}}`,
	}
	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(strings.Join(reqs, "\n")+"\n"), &out); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 responses, got %d: %s", len(lines), out.String())
	}

	// id=4 (missing input_id on withdraw) must return isError=true without hitting backend.
	var errResp struct {
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[3]), &errResp); err != nil || !errResp.Result.IsError {
		t.Fatalf("expected isError=true for missing input_id, got %s", lines[3])
	}

	if len(cb.calls) != 4 {
		t.Fatalf("expected 4 backend calls, got %d", len(cb.calls))
	}
	if cb.calls[0].Action != "send" || cb.calls[0].Payload["action"] != "list_queue" || cb.calls[0].Payload["childTaskId"] != "tsk_c1" {
		t.Fatalf("unexpected list_queue call: %+v", cb.calls[0])
	}
	if cb.calls[1].Action != "send" || cb.calls[1].Payload["action"] != "withdraw" || cb.calls[1].Payload["inputId"] != "inp_1" {
		t.Fatalf("unexpected withdraw call: %+v", cb.calls[1])
	}
	if cb.calls[2].Action != "send" || cb.calls[2].Payload["action"] != "replace" || cb.calls[2].Payload["inputId"] != "inp_2" || cb.calls[2].Payload["message"] != "Updated instructions" {
		t.Fatalf("unexpected replace call: %+v", cb.calls[2])
	}
	cc, _ := cb.calls[3].Payload["claim_check"].(map[string]any)
	if cb.calls[3].Action != "bus-say" || cb.calls[3].Payload["wake"] != true || cc["delivery_id"] != "dlv_1" {
		t.Fatalf("unexpected bus-say call: %+v", cb.calls[3])
	}
}

func TestMCPServer_OrbitSpawnChildFullBypassExplicitPermission(t *testing.T) {
	cb := &captureBackend{}
	srv := New(cb, &bytes.Buffer{})

	reqs := []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"orbit_spawn_child","arguments":{"goal":"Review diff","adapter":"codex","mode":"full"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"orbit_spawn_child","arguments":{"goal":"Run checks","adapter":"agy","mode":"yolo"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"orbit_spawn_child","arguments":{"goal":"Careful edit","adapter":"codex","mode":"auto"}}}`,
	}
	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(strings.Join(reqs, "\n")+"\n"), &out); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}
	if len(cb.calls) != 3 {
		t.Fatalf("expected 3 spawn calls, got %d", len(cb.calls))
	}
	for i, c := range cb.calls {
		if _, exists := c.Payload["explicitFullPermission"]; exists {
			t.Fatalf("agent MCP spawn[%d] must never self-grant explicitFullPermission: %+v", i, c.Payload)
		}
	}
	cfg0, _ := cb.calls[0].Payload["config"].(map[string]string)
	cfg1, _ := cb.calls[1].Payload["config"].(map[string]string)
	if cfg0["mode"] != "full" || cfg1["mode"] != "yolo" {
		t.Fatalf("expected requested mode forwarded in config, got %+v / %+v", cfg0, cfg1)
	}
}

func TestMCPServer_ProfilesAndSelectiveAlwaysLoadMeta(t *testing.T) {
	if NormalizeProfile("") != ProfileTop || NormalizeProfile("unknown") != ProfileTop || NormalizeProfile(" REVIEWER ") != ProfileReviewer {
		t.Fatalf("unexpected NormalizeProfile results")
	}

	topRaw, err := json.Marshal(ToolDefinitionsForProfile(ProfileTop))
	if err != nil {
		t.Fatal(err)
	}

	profileCases := []struct {
		profile        string
		wantNames      []string
		wantAlwaysLoad map[string]bool
		narrowBusSay   bool
		disallowed     []string
	}{
		{
			profile: ProfileTop,
			wantNames: []string{
				"orbit_spawn_child", "orbit_list_children", "orbit_send_child", "orbit_read_child",
				"orbit_cancel_child",
				"bus_say", "bus_read", "bus_news", "bus_subscribe",
			},
			wantAlwaysLoad: map[string]bool{
				"orbit_spawn_child":   true,
				"orbit_list_children": true,
				"orbit_read_child":    true,
				"bus_say":             true,
				"bus_read":            true,
				"bus_news":            true,
				"bus_subscribe":       true,
			},
		},
		{
			profile: ProfileChild,
			wantNames: []string{
				"orbit_list_children", "orbit_send_child", "orbit_read_child",
				"bus_say", "bus_read",
			},
			wantAlwaysLoad: map[string]bool{
				"bus_say":  true,
				"bus_read": true,
			},
			narrowBusSay: true,
			disallowed:   []string{"orbit_spawn_child", "orbit_cancel_child", "bus_news", "bus_subscribe", "bus_schedule"},
		},
		{
			profile: ProfileReviewer,
			wantNames: []string{
				"orbit_list_children", "orbit_read_child",
				"bus_say", "bus_read",
			},
			wantAlwaysLoad: map[string]bool{
				"bus_say":  true,
				"bus_read": true,
			},
			narrowBusSay: true,
			disallowed:   []string{"orbit_spawn_child", "orbit_send_child", "orbit_cancel_child", "bus_news", "bus_subscribe", "bus_schedule"},
		},
		{
			profile: ProfilePA,
			wantNames: []string{
				"orbit_spawn_child", "orbit_list_children", "orbit_send_child", "orbit_read_child", "orbit_cancel_child",
				"bus_say", "bus_read", "bus_news", "bus_subscribe",
			},
			wantAlwaysLoad: map[string]bool{
				"orbit_spawn_child":   true,
				"orbit_list_children": true,
				"orbit_read_child":    true,
				"bus_say":             true,
				"bus_read":            true,
				"bus_news":            true,
				"bus_subscribe":       true,
			},
		},
	}

	for _, tc := range profileCases {
		t.Run(tc.profile, func(t *testing.T) {
			cb := &captureBackend{}
			srv := NewWithProfile(cb, tc.profile, &bytes.Buffer{})

			reqs := []string{`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`}
			for i, badTool := range tc.disallowed {
				reqs = append(reqs, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":{}}}`, i+10, badTool))
			}

			var out bytes.Buffer
			if err := srv.ServeStdio(context.Background(), strings.NewReader(strings.Join(reqs, "\n")+"\n"), &out); err != nil {
				t.Fatalf("ServeStdio(%s): %v", tc.profile, err)
			}
			lines := strings.Split(strings.TrimSpace(out.String()), "\n")
			if len(lines) != len(reqs) {
				t.Fatalf("profile %s: got %d responses, want %d", tc.profile, len(lines), len(reqs))
			}

			var listResp struct {
				Result struct {
					Tools []struct {
						Name        string         `json:"name"`
						Description string         `json:"description"`
						InputSchema map[string]any `json:"inputSchema"`
						Meta        map[string]any `json:"_meta"`
					} `json:"tools"`
				} `json:"result"`
			}
			if err := json.Unmarshal([]byte(lines[0]), &listResp); err != nil {
				t.Fatalf("decode tools/list: %v", err)
			}
			if len(listResp.Result.Tools) != len(tc.wantNames) {
				t.Fatalf("profile %s: got %d tools, want %d", tc.profile, len(listResp.Result.Tools), len(tc.wantNames))
			}
			for i, want := range tc.wantNames {
				got := listResp.Result.Tools[i]
				if got.Name != want {
					t.Fatalf("profile %s tool[%d]=%q, want %q", tc.profile, i, got.Name, want)
				}
				if tc.wantAlwaysLoad[want] {
					if got.Meta == nil || got.Meta["antigravity/alwaysLoad"] != true {
						t.Fatalf("profile %s tool %s missing alwaysLoad _meta: %+v", tc.profile, want, got.Meta)
					}
				} else if got.Meta != nil {
					t.Fatalf("profile %s tool %s must omit _meta: %+v", tc.profile, want, got.Meta)
				}
				if want == "bus_say" {
					props, _ := got.InputSchema["properties"].(map[string]any)
					if tc.narrowBusSay {
						for _, omitted := range []string{"edit_of", "spoken", "end", "wake"} {
							if _, present := props[omitted]; present {
								t.Fatalf("profile %s bus_say schema must omit %q, got props=%+v", tc.profile, omitted, props)
							}
						}
					} else {
						for _, presentKey := range []string{"edit_of", "spoken", "end", "wake"} {
							if _, present := props[presentKey]; !present {
								t.Fatalf("profile %s bus_say schema must include %q", tc.profile, presentKey)
							}
						}
					}
				}
			}

			if tc.profile != ProfileTop && tc.profile != ProfilePA {
				profRaw, _ := json.Marshal(ToolDefinitionsForProfile(tc.profile))
				if len(profRaw) >= len(topRaw) {
					t.Fatalf("expected profile %s bytes (%d) < top bytes (%d)", tc.profile, len(profRaw), len(topRaw))
				}
			}

			for i, badTool := range tc.disallowed {
				var callResp struct {
					Result struct {
						IsError bool `json:"isError"`
						Content []struct {
							Text string `json:"text"`
						} `json:"content"`
					} `json:"result"`
				}
				if err := json.Unmarshal([]byte(lines[i+1]), &callResp); err != nil {
					t.Fatalf("decode call resp for %s: %v", badTool, err)
				}
				if !callResp.Result.IsError || len(callResp.Result.Content) == 0 || !strings.Contains(callResp.Result.Content[0].Text, tc.profile) {
					t.Fatalf("profile %s tool %s expected profile rejection error, got %s", tc.profile, badTool, lines[i+1])
				}
			}
			if len(cb.calls) != 0 {
				t.Fatalf("profile %s out-of-profile calls must not hit backend, got %+v", tc.profile, cb.calls)
			}
		})
	}

	// Retired board tools must be rejected as unknown tools even in ProfileTop.
	cb := &captureBackend{}
	srv := NewWithProfile(cb, ProfileTop, &bytes.Buffer{})
	var retiredOut bytes.Buffer
	retiredReqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":101,"method":"tools/call","params":{"name":"orbit_board_read","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":102,"method":"tools/call","params":{"name":"orbit_board_post","arguments":{"body":"hi"}}}`,
	}, "\n") + "\n"
	if err := srv.ServeStdio(context.Background(), strings.NewReader(retiredReqs), &retiredOut); err != nil {
		t.Fatalf("ServeStdio retired board tools: %v", err)
	}
	for _, ln := range strings.Split(strings.TrimSpace(retiredOut.String()), "\n") {
		if !strings.Contains(ln, `"isError":true`) || !strings.Contains(ln, "unknown tool") {
			t.Fatalf("expected unknown tool error for retired board tool, got: %s", ln)
		}
	}
	if len(cb.calls) != 0 {
		t.Fatalf("retired board tool calls must never hit backend, got %+v", cb.calls)
	}

	// Child/reviewer wire compatibility: bus_say calls remain compatible even with narrower schema.
	childCB := &captureBackend{}
	childSrv := NewWithProfile(childCB, ProfileChild, &bytes.Buffer{})
	var childOut bytes.Buffer
	childReqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":201,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"@parent","body":"ready"}}}`,
		`{"jsonrpc":"2.0","id":202,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","body":"compat","edit_of":"evt_1","spoken":"hi"}}}`,
	}, "\n") + "\n"
	if err := childSrv.ServeStdio(context.Background(), strings.NewReader(childReqs), &childOut); err != nil {
		t.Fatalf("ServeStdio child wire compat: %v", err)
	}
	if len(childCB.calls) != 2 || childCB.calls[0].Payload["to"] != "@parent" || childCB.calls[1].Payload["edit_of"] != "evt_1" || childCB.calls[1].Payload["spoken"] != "hi" {
		t.Fatalf("expected child bus_say wire compatibility, got %+v", childCB.calls)
	}
}

func TestMCPServer_BusSayEditOfSchemaAndValidation(t *testing.T) {
	t.Parallel()
	cb := &captureBackend{}
	srv := NewWithProfile(cb, ProfilePA, &bytes.Buffer{})

	// Verify bus_say schema exposes edit_of and orbit-ui detail structural contracts.
	var foundEditOf bool
	for _, def := range ToolDefinitionsForProfile(ProfilePA) {
		if def.Name == "bus_say" {
			props, _ := def.InputSchema["properties"].(map[string]any)
			if editProp, ok := props["edit_of"].(map[string]any); ok {
				foundEditOf = true
				desc, _ := editProp["description"].(string)
				if !strings.Contains(desc, "~~strikethrough~~") {
					t.Fatalf("edit_of schema missing strikethrough contract token: %q", desc)
				}
			}
			if detProp, ok := props["detail"].(map[string]any); ok {
				desc, _ := detProp["description"].(string)
				for _, tok := range []string{"seg|switch|checks|slider|input|metric|action", "info", `mode="async"`} {
					if !strings.Contains(desc, tok) {
						t.Fatalf("detail schema missing orbit-ui contract token %q: %q", tok, desc)
					}
				}
			}
		}
	}
	if !foundEditOf {
		t.Fatal("expected bus_say schema in ProfilePA to declare edit_of")
	}

	reqs := []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","body":"Updated answer","edit_of":"evt_orig_1","end":true}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"@parent","body":"Invalid edit","edit_of":"evt_orig_1"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","body":"Clear detail","edit_of":"evt_orig_1","detail":""}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","body":"Null detail preserves","edit_of":"evt_orig_1","detail":null}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","body":"Non-edit empty detail","detail":""}}}`,
	}
	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(strings.Join(reqs, "\n")+"\n"), &out); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("got %d responses, want 5: %s", len(lines), out.String())
	}
	if len(cb.calls) != 4 || cb.calls[0].Action != "bus-say" || cb.calls[0].Payload["edit_of"] != "evt_orig_1" || cb.calls[0].Payload["end"] != true {
		t.Fatalf("unexpected backend calls: %+v", cb.calls)
	}
	if _, hasDet := cb.calls[0].Payload["detail"]; hasDet {
		t.Fatalf("omitted detail on edit_of must omit detail key, got %+v", cb.calls[0].Payload)
	}
	if det, hasDet := cb.calls[1].Payload["detail"]; !hasDet || det != "" {
		t.Fatalf("explicit detail=\"\" on edit_of must forward detail:\"\", got %+v", cb.calls[1].Payload)
	}
	if _, hasDet := cb.calls[2].Payload["detail"]; hasDet {
		t.Fatalf("null detail on edit_of must omit detail key, got %+v", cb.calls[2].Payload)
	}
	if _, hasDet := cb.calls[3].Payload["detail"]; hasDet {
		t.Fatalf("non-edit empty detail must omit detail key, got %+v", cb.calls[3].Payload)
	}
	var errResp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &errResp); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if !errResp.Result.IsError || len(errResp.Result.Content) == 0 || !strings.Contains(errResp.Result.Content[0].Text, "edit_of requires to=user") {
		t.Fatalf("expected edit_of non-user rejection, got %s", lines[1])
	}
}

func TestBusSaySpokenFieldForwarding(t *testing.T) {
	t.Parallel()
	// Verify bus_say exposes optional spoken property without increasing total tool count.
	defs := ToolDefinitions()
	var busSayDef *mcpToolDef
	for i := range defs {
		if defs[i].Name == "bus_say" {
			busSayDef = &defs[i]
			break
		}
	}
	if busSayDef == nil {
		t.Fatal("missing bus_say definition")
	}
	props, _ := busSayDef.InputSchema["properties"].(map[string]any)
	if _, ok := props["spoken"]; !ok {
		t.Fatalf("bus_say inputSchema missing optional spoken property: %+v", props)
	}

	cb := &captureBackend{}
	srv := New(cb, &bytes.Buffer{})
	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":" USER ","body":"检查完成","spoken":"確認が終わりました。","end":true}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"tsk_PeerMixed","body":"ping","spoken":"ignored for peer"}}}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(reqs), &out); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	if len(cb.calls) != 2 {
		t.Fatalf("expected 2 delegate calls, got %d", len(cb.calls))
	}
	if cb.calls[0].Payload["to"] != "user" || cb.calls[0].Payload["spoken"] != "確認が終わりました。" || cb.calls[0].Payload["end"] != true {
		t.Fatalf("expected normalized to=user + spoken + end forwarded, got %+v", cb.calls[0].Payload)
	}
	if cb.calls[1].Payload["to"] != "tsk_PeerMixed" {
		t.Fatalf("expected non-reserved taskId to preserve case, got %+v", cb.calls[1].Payload)
	}
	if _, exists := cb.calls[1].Payload["spoken"]; exists {
		t.Fatalf("spoken must be omitted for non-user target, got %+v", cb.calls[1].Payload)
	}

	// Verify bus_say schema exposes detail and requires only "to", and test detail-only, body+detail, and validation rejections.
	if _, ok := props["detail"]; !ok {
		t.Fatalf("bus_say inputSchema missing optional detail property: %+v", props)
	}
	reqList, _ := busSayDef.InputSchema["required"].([]string)
	if len(reqList) != 1 || reqList[0] != "to" {
		t.Fatalf("expected bus_say required=[\"to\"], got %+v", busSayDef.InputSchema["required"])
	}

	cb2 := &captureBackend{}
	srv2 := New(cb2, &bytes.Buffer{})
	detReqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","detail":"| A | B |\n| - | - |","end":true}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","body":"Done","detail":"Full breakdown"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"@parent","body":"hi","detail":"forbidden"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"@parent"}}}`,
	}, "\n") + "\n"
	var out2 bytes.Buffer
	if err := srv2.ServeStdio(context.Background(), strings.NewReader(detReqs), &out2); err != nil {
		t.Fatalf("ServeStdio detail cases: %v", err)
	}
	lines2 := strings.Split(strings.TrimSpace(out2.String()), "\n")
	if len(lines2) != 5 {
		t.Fatalf("expected 5 detail responses, got %d: %s", len(lines2), out2.String())
	}
	if len(cb2.calls) != 2 {
		t.Fatalf("expected 2 valid backend calls, got %d: %+v", len(cb2.calls), cb2.calls)
	}
	if _, hasBody := cb2.calls[0].Payload["body"]; hasBody || cb2.calls[0].Payload["detail"] != "| A | B |\n| - | - |" || cb2.calls[0].Payload["end"] != true {
		t.Fatalf("unexpected detail-only call payload: %+v", cb2.calls[0].Payload)
	}
	if cb2.calls[1].Payload["body"] != "Done" || cb2.calls[1].Payload["detail"] != "Full breakdown" {
		t.Fatalf("unexpected body+detail call payload: %+v", cb2.calls[1].Payload)
	}
	for idx, wantSubstr := range map[int]string{
		2: "detail requires to=user",
		3: "body or detail is required",
		4: "to and body are required",
	} {
		var errResp struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(lines2[idx]), &errResp); err != nil || !errResp.Result.IsError || len(errResp.Result.Content) == 0 || !strings.Contains(errResp.Result.Content[0].Text, wantSubstr) {
			t.Fatalf("case[%d] expected isError containing %q, got %s", idx, wantSubstr, lines2[idx])
		}
	}
}

func TestMCPServer_UnifiedBusSubscribeSchemaAndRouting(t *testing.T) {
	t.Parallel()

	defs := ToolDefinitions()
	var subDef *mcpToolDef
	for i := range defs {
		if defs[i].Name == "bus_schedule" {
			t.Fatal("bus_schedule must be hidden from tools/list")
		}
		if defs[i].Name == "bus_subscribe" {
			subDef = &defs[i]
		}
	}
	if subDef == nil {
		t.Fatal("missing bus_subscribe tool definition")
	}
	// Verify webhook -> rss -> github -> cron priority ordering in description.
	desc := strings.ToLower(subDef.Description)
	whIdx := strings.Index(desc, "webhook:")
	rssIdx := strings.Index(desc, "add_rss")
	ghIdx := strings.Index(desc, "add_github")
	cronIdx := strings.Index(desc, `action="cron"`)
	if !(whIdx >= 0 && whIdx < rssIdx && rssIdx < ghIdx && ghIdx < cronIdx) {
		t.Fatalf("expected webhook -> rss -> github -> cron order in bus_subscribe description, got: %q", subDef.Description)
	}
	props, _ := subDef.InputSchema["properties"].(map[string]any)
	for _, key := range []string{"repo", "events", "schedule_id", "rule_kind", "delay_sec", "run_at", "interval_sec", "cron_expr", "timezone", "body", "meta", "max_runs"} {
		if _, ok := props[key]; !ok {
			t.Fatalf("bus_subscribe schema missing property %q", key)
		}
	}

	cases := []struct {
		name       string
		profile    string
		tool       string
		argsJSON   string
		wantAction string
		wantErr    string
		check      func(t *testing.T, payload map[string]any)
	}{
		{
			name:       "cron_infers_cron_rule_kind",
			profile:    ProfileTop,
			tool:       "bus_subscribe",
			argsJSON:   `{"action":"cron","cron_expr":"0 9 * * *","timezone":"Asia/Tokyo","body":"Daily check","max_runs":5}`,
			wantAction: "bus-schedule",
			check: func(t *testing.T, p map[string]any) {
				if p["action"] != "create" || p["rule_kind"] != "cron" || p["cron_expr"] != "0 9 * * *" || p["timezone"] != "Asia/Tokyo" || p["max_runs"] != 5 {
					t.Fatalf("unexpected cron payload: %+v", p)
				}
			},
		},
		{
			name:       "schedule_alias_infers_interval",
			profile:    ProfilePA,
			tool:       "bus_subscribe",
			argsJSON:   `{"action":"schedule","interval_sec":300,"body":"Check metrics"}`,
			wantAction: "bus-schedule",
			check: func(t *testing.T, p map[string]any) {
				if p["action"] != "create" || p["rule_kind"] != "interval" || p["interval_sec"] != 300 {
					t.Fatalf("unexpected schedule alias payload: %+v", p)
				}
			},
		},
		{
			name:       "timer_alias_infers_once",
			profile:    ProfileTop,
			tool:       "bus_subscribe",
			argsJSON:   `{"action":"timer","delay_sec":120,"body":"Follow up","target_id":"spawn:demo-app","meta":{"adapter":"codex"}}`,
			wantAction: "bus-schedule",
			check: func(t *testing.T, p map[string]any) {
				meta, _ := p["meta"].(map[string]any)
				if p["action"] != "create" || p["rule_kind"] != "once" || p["delay_sec"] != 120 || p["target_id"] != "spawn:demo-app" || meta["adapter"] != "codex" {
					t.Fatalf("unexpected timer alias payload: %+v", p)
				}
			},
		},
		{
			name:       "unsubscribe_schedule_id_routes_cancel",
			profile:    ProfileTop,
			tool:       "bus_subscribe",
			argsJSON:   `{"action":"unsubscribe","schedule_id":"sch_42"}`,
			wantAction: "bus-schedule",
			check: func(t *testing.T, p map[string]any) {
				if p["action"] != "cancel" || p["schedule_id"] != "sch_42" {
					t.Fatalf("unexpected unsubscribe schedule cancel payload: %+v", p)
				}
			},
		},
		{
			name:       "cancel_cron_alias_routes_cancel",
			profile:    ProfileTop,
			tool:       "bus_subscribe",
			argsJSON:   `{"action":"cancel_cron","schedule_id":"sch_99"}`,
			wantAction: "bus-schedule",
			check: func(t *testing.T, p map[string]any) {
				if p["action"] != "cancel" || p["schedule_id"] != "sch_99" {
					t.Fatalf("unexpected cancel_cron payload: %+v", p)
				}
			},
		},
		{
			name:       "unsubscribe_topic_routes_bus_subscribe",
			profile:    ProfileTop,
			tool:       "bus_subscribe",
			argsJSON:   `{"action":"unsubscribe","topic_id":"github:example-org/orbit-app"}`,
			wantAction: "bus-subscribe",
			check: func(t *testing.T, p map[string]any) {
				if p["action"] != "unsubscribe" || p["topic_id"] != "github:example-org/orbit-app" {
					t.Fatalf("unexpected unsubscribe topic payload: %+v", p)
				}
			},
		},
		{
			name:       "add_github_forwards_repo_and_events",
			profile:    ProfileTop,
			tool:       "bus_subscribe",
			argsJSON:   `{"action":"add_github","repo":"example-org/orbit-app","events":["workflow_runs","pulls"],"wake_mode":"match","wake_filter":"failure"}`,
			wantAction: "bus-subscribe",
			check: func(t *testing.T, p map[string]any) {
				evs, _ := p["events"].([]string)
				if p["action"] != "add_github" || p["repo"] != "example-org/orbit-app" || len(evs) != 2 || evs[0] != "workflow_runs" || evs[1] != "pulls" {
					t.Fatalf("unexpected add_github payload: %+v", p)
				}
			},
		},
		{
			name:       "hidden_bus_schedule_alias_works_in_pa",
			profile:    ProfilePA,
			tool:       "bus_schedule",
			argsJSON:   `{"action":"list"}`,
			wantAction: "bus-schedule",
			check: func(t *testing.T, p map[string]any) {
				if p["action"] != "list" {
					t.Fatalf("unexpected hidden bus_schedule payload: %+v", p)
				}
			},
		},
		{
			name:     "hidden_bus_schedule_blocked_in_child",
			profile:  ProfileChild,
			tool:     "bus_schedule",
			argsJSON: `{"action":"list"}`,
			wantErr:  "not available in MCP profile",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cb := &captureBackend{}
			srv := NewWithProfile(cb, tc.profile, &bytes.Buffer{})
			req := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`+"\n", tc.tool, tc.argsJSON)
			var out bytes.Buffer
			if err := srv.ServeStdio(context.Background(), strings.NewReader(req), &out); err != nil {
				t.Fatalf("ServeStdio: %v", err)
			}
			var resp struct {
				Result struct {
					IsError bool `json:"isError"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
			}
			if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v (%s)", err, out.String())
			}
			if tc.wantErr != "" {
				if !resp.Result.IsError || len(resp.Result.Content) == 0 || !strings.Contains(resp.Result.Content[0].Text, tc.wantErr) {
					t.Fatalf("expected error containing %q, got %s", tc.wantErr, out.String())
				}
				if len(cb.calls) != 0 {
					t.Fatalf("expected 0 backend calls on error, got %+v", cb.calls)
				}
				return
			}
			if resp.Result.IsError || len(cb.calls) != 1 || cb.calls[0].Action != tc.wantAction {
				t.Fatalf("expected 1 call to %q, got isErr=%v calls=%+v resp=%s", tc.wantAction, resp.Result.IsError, cb.calls, out.String())
			}
			if tc.check != nil {
				tc.check(t, cb.calls[0].Payload)
			}
		})
	}
}

type deadlineSpyRoundTripper struct {
	base http.RoundTripper
	mu   sync.Mutex
	dls  []time.Time
}

func (s *deadlineSpyRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if dl, ok := req.Context().Deadline(); ok {
		s.mu.Lock()
		s.dls = append(s.dls, dl)
		s.mu.Unlock()
	}
	return s.base.RoundTrip(req)
}

func TestMCPServer_BusReadWaitMsSchemaClampingAndDeadline(t *testing.T) {
	t.Parallel()

	// 1. Only top-level sessions can request standby.
	for _, profile := range []string{ProfileTop, ProfilePA, ProfileChild, ProfileReviewer} {
		var props map[string]any
		for _, def := range ToolDefinitionsForProfile(profile) {
			if def.Name == "bus_read" {
				props, _ = def.InputSchema["properties"].(map[string]any)
			}
		}
		if props == nil {
			t.Fatalf("profile %q: missing bus_read schema", profile)
		}
		if profile == ProfileTop || profile == ProfilePA {
			if wm, _ := props["wait_ms"].(map[string]any); wm["type"] != "integer" {
				t.Fatalf("profile %q: missing integer wait_ms", profile)
			}
		} else if _, ok := props["wait_ms"]; ok {
			t.Fatalf("profile %q: unexpected wait_ms", profile)
		}
	}

	// 2. Verify wait_ms forwarding and [0, 60000] clamping via ServeStdio.
	cb := &captureBackend{}
	srv := New(cb, &bytes.Buffer{})
	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"bus_read","arguments":{"wait_ms":45000}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"bus_read","arguments":{"wait_ms":999999}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"bus_read","arguments":{"wait_ms":0}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"bus_read","arguments":{"wait_ms":-50}}}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(reqs), &out); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	if len(cb.calls) != 4 {
		t.Fatalf("expected 4 bus-read calls, got %d", len(cb.calls))
	}
	byID := map[int]map[string]any{}
	for _, ln := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var rpcResp struct {
			ID     int `json:"id"`
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(ln), &rpcResp); err != nil || len(rpcResp.Result.Content) == 0 {
			t.Fatalf("bad JSON-RPC response line: %s", ln)
		}
		var body struct {
			Payload map[string]any `json:"payload"`
		}
		if err := json.Unmarshal([]byte(rpcResp.Result.Content[0].Text), &body); err != nil {
			t.Fatalf("bad tool payload JSON: %s", rpcResp.Result.Content[0].Text)
		}
		byID[rpcResp.ID] = body.Payload
	}
	if byID[1]["wait_ms"] != float64(45000) {
		t.Fatalf("expected wait_ms=45000 forwarded for id=1, got %+v", byID[1])
	}
	if byID[2]["wait_ms"] != float64(60000) {
		t.Fatalf("expected wait_ms clamped to 60000 for id=2, got %+v", byID[2])
	}
	for _, id := range []int{3, 4} {
		if _, exists := byID[id]["wait_ms"]; exists {
			t.Fatalf("id=%d expected wait_ms omitted for <=0, got %+v", id, byID[id])
		}
	}

	// 3. Verify SocketBackend bypasses fixed client Timeout and sets 30s+waitMs context deadline when wait_ms > 0.
	tmp := testutil.TempDir(t)
	sockPath := filepath.Join(tmp, "wait.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	})
	mux := http.NewServeMux()
	mux.HandleFunc("/delegate/bus-read", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(160 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"messages":[]}`))
	})
	httpSrv := &http.Server{Handler: mux}
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() { _ = httpSrv.Close() })

	backend := NewSocketBackend(sockPath, "tok-wait")
	spy := &deadlineSpyRoundTripper{base: backend.HTTPClient.Transport}
	backend.HTTPClient.Transport = spy
	backend.HTTPClient.Timeout = 50 * time.Millisecond

	// Without wait_ms, the 50ms client Timeout aborts the 110ms server response.
	if _, err := backend.CallDelegate(context.Background(), "bus-read", map[string]any{}); err == nil {
		t.Fatal("expected fixed client timeout error when wait_ms is omitted")
	}

	// With wait_ms=45000, SocketBackend drops fixed client Timeout and uses a 30s+45s per-call context deadline.
	before := time.Now()
	raw, err := backend.CallDelegate(context.Background(), "bus-read", map[string]any{"wait_ms": 45000})
	if err != nil {
		t.Fatalf("expected bus-read(wait_ms=45000) to bypass fixed client timeout, got: %v", err)
	}
	if !strings.Contains(string(raw), `"messages"`) {
		t.Fatalf("unexpected response: %s", raw)
	}
	spy.mu.Lock()
	var gotDeadline time.Time
	if len(spy.dls) > 0 {
		gotDeadline = spy.dls[len(spy.dls)-1]
	}
	spy.mu.Unlock()
	if gotDeadline.IsZero() {
		t.Fatal("expected per-call context deadline for bus-read(wait_ms=45000)")
	}
	delta := gotDeadline.Sub(before)
	if delta < 70*time.Second || delta > 78*time.Second {
		t.Fatalf("expected deadline around 75s (30s+45s), got %v", delta)
	}

	// 4. Verify standby bus_read(wait_ms>0) in ServeStdio never blocks a following bus_say,
	//    serializes stdout response writes, and still sends bus_read ACK strictly after writing stdout.
	sayHit := make(chan time.Time, 1)
	readEntered := make(chan struct{}, 1)
	releaseRead := make(chan struct{})
	ackSeen := make(chan struct{}, 1)
	var orderMu sync.Mutex
	var events []string
	recordEvent := func(ev string) {
		orderMu.Lock()
		events = append(events, ev)
		orderMu.Unlock()
	}

	concSock := filepath.Join(tmp, "conc.sock")
	concLn, err := net.Listen("unix", concSock)
	if err != nil {
		t.Fatalf("listen conc unix: %v", err)
	}
	t.Cleanup(func() {
		_ = concLn.Close()
		_ = os.Remove(concSock)
	})
	concMux := http.NewServeMux()
	concMux.HandleFunc("/delegate/bus-read", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if _, hasAck := body["ack"]; hasAck {
			recordEvent("ack")
			ackSeen <- struct{}{}
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		readEntered <- struct{}{}
		select {
		case <-releaseRead:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte(`{"messages":[{"msg_id":"m_1","body":"hello"}],"input_receipts":[{"attempt_id":"att_1","msg_id":"m_1","body_sha256":"abc"}]}`))
	})
	concMux.HandleFunc("/delegate/bus-say", func(w http.ResponseWriter, r *http.Request) {
		sayHit <- time.Now()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"delivered":"user"}`))
	})
	concHTTP := &http.Server{Handler: concMux}
	go func() { _ = concHTTP.Serve(concLn) }()
	t.Cleanup(func() { _ = concHTTP.Close() })

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- New(NewSocketBackend(concSock, "tok-conc"), &bytes.Buffer{}).ServeStdio(context.Background(), inR, outW)
		_ = outW.Close()
	}()

	respLines := make(chan string, 4)
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			ln := sc.Text()
			if strings.Contains(ln, `"id":101`) {
				recordEvent("write_bus_read")
			}
			respLines <- ln
		}
		close(respLines)
	}()

	// Send bus_read(wait_ms=45000) FIRST, then bus_say immediately while bus_read is blocked in standby.
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":101,"method":"tools/call","params":{"name":"bus_read","arguments":{"wait_ms":45000}}}`+"\n")
	select {
	case <-readEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for standby bus_read to reach runner socket")
	}
	saySentAt := time.Now()
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":102,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","body":"spoken reply","end":true}}}`+"\n")

	select {
	case hitAt := <-sayHit:
		if d := hitAt.Sub(saySentAt); d > 200*time.Millisecond {
			t.Fatalf("bus_say was delayed by active standby bus_read: took %v", d)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("bus_say blocked behind standby bus_read(wait_ms=45000)")
	}
	select {
	case firstResp := <-respLines:
		if !strings.Contains(firstResp, `"id":102`) || !strings.Contains(firstResp, "delivered") {
			t.Fatalf("expected bus_say response first while bus_read is waiting, got: %s", firstResp)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for bus_say JSON-RPC response")
	}

	// Release standby bus_read and verify response is written BEFORE ACK is sent and EOF waits cleanly.
	close(releaseRead)
	_ = inW.Close()

	select {
	case secondResp := <-respLines:
		if !strings.Contains(secondResp, `"id":101`) || !strings.Contains(secondResp, "hello") || strings.Contains(secondResp, "input_receipts") {
			t.Fatalf("unexpected standby bus_read JSON-RPC response: %s", secondResp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for standby bus_read JSON-RPC response")
	}
	select {
	case <-ackSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for 2-phase bus_read ACK")
	}
	if err := <-serveDone; err != nil {
		t.Fatalf("ServeStdio returned error: %v", err)
	}
	orderMu.Lock()
	gotEvents := append([]string(nil), events...)
	orderMu.Unlock()
	if len(gotEvents) != 2 || gotEvents[0] != "write_bus_read" || gotEvents[1] != "ack" {
		t.Fatalf("expected write_bus_read strictly before ack, got %v", gotEvents)
	}
}

func TestBusSayItemsSchemaAndValidation(t *testing.T) {
	t.Parallel()

	for _, profile := range []string{ProfileTop, ProfilePA} {
		var found *mcpToolDef
		for _, def := range ToolDefinitionsForProfile(profile) {
			if def.Name == "bus_say" {
				d := def
				found = &d
				break
			}
		}
		if found == nil {
			t.Fatalf("profile %q missing bus_say tool", profile)
		}
		props, _ := found.InputSchema["properties"].(map[string]any)
		itemsSchema, ok := props["items"].(map[string]any)
		if !ok || itemsSchema["type"] != "array" || itemsSchema["maxItems"] != MaxBusSayItems {
			t.Fatalf("profile %q bus_say items schema mismatch: %+v", profile, props["items"])
		}
	}
	for _, narrow := range []string{ProfileChild, ProfileReviewer} {
		for _, def := range ToolDefinitionsForProfile(narrow) {
			if def.Name == "bus_say" {
				props, _ := def.InputSchema["properties"].(map[string]any)
				if _, hasItems := props["items"]; hasItems {
					t.Fatalf("narrow profile %q must not advertise user-only items property", narrow)
				}
			}
		}
	}

	cb := &captureBackend{}
	srv := New(cb, &bytes.Buffer{})
	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","items":["  First beat  ","","Second beat"],"end":true}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","body":"Lead","items":["Follow 1","Follow 2"],"reply_to":"inp_9"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"@parent","items":["Invalid target"]}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","edit_of":"evt_1","items":["No edit_of"]}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","detail":"| A | B |","items":["No detail"]}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","body":"1","items":["2","3","4","5","6","7","8","9"]}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","items":["ok",123]}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"bus_say","arguments":{"to":"user","items":["   ",""]}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(reqs), &out); err != nil {
		t.Fatalf("ServeStdio items cases: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 8 {
		t.Fatalf("expected 8 JSON-RPC responses, got %d: %s", len(lines), out.String())
	}
	if len(cb.calls) != 2 {
		t.Fatalf("expected 2 valid delegate calls, got %d: %+v", len(cb.calls), cb.calls)
	}
	gotItems0, _ := cb.calls[0].Payload["items"].([]string)
	if len(gotItems0) != 2 || gotItems0[0] != "First beat" || gotItems0[1] != "Second beat" || cb.calls[0].Payload["end"] != true {
		t.Fatalf("unexpected items-only call payload: %+v", cb.calls[0].Payload)
	}
	gotItems1, _ := cb.calls[1].Payload["items"].([]string)
	if cb.calls[1].Payload["body"] != "Lead" || len(gotItems1) != 2 || cb.calls[1].Payload["reply_to"] != "inp_9" {
		t.Fatalf("unexpected body+items call payload: %+v", cb.calls[1].Payload)
	}

	wantErrs := map[int]string{
		2: "items requires to=user",
		3: "items cannot be combined with edit_of",
		4: "items cannot be combined with detail",
		5: "at most 8",
		6: "array of strings",
		7: "body or detail is required",
	}
	for idx, wantSub := range wantErrs {
		var resp struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(lines[idx]), &resp); err != nil || !resp.Result.IsError || len(resp.Result.Content) == 0 || !strings.Contains(resp.Result.Content[0].Text, wantSub) {
			t.Fatalf("response[%d] expected error containing %q, got %s", idx, wantSub, lines[idx])
		}
	}
}
