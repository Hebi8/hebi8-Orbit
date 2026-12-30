package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBusCLI_SocketAndHubRouting(t *testing.T) {
	sockDir, err := os.MkdirTemp("", "h8ocli*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "r.sock")

	var mu sync.Mutex
	var lastSockAction string
	var lastSockBody map[string]any

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	})
	sockMux := http.NewServeMux()
	for _, act := range []string{"bus-say", "bus-read", "bus-news", "bus-subscribe", "bus-schedule", "bus-hook-check"} {
		a := act
		sockMux.HandleFunc("/delegate/"+a, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Orbit-Delegate-Token") != "tok-bus-cli" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			lastSockAction = a
			lastSockBody = body
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"via": "socket", "action": a})
		})
	}
	sockSrv := &http.Server{Handler: sockMux}
	go func() { _ = sockSrv.Serve(ln) }()
	t.Cleanup(func() { _ = sockSrv.Close() })

	var lastHubPath string
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastHubPath = r.Method + " " + r.URL.Path
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"via": "hub", "path": r.URL.Path})
	}))
	defer hubSrv.Close()

	// 1. Inside Runner session (ORBIT_RUNNER_SOCK + ORBIT_DELEGATE_TOKEN) -> routes via Runner Socket.
	t.Setenv("ORBIT_RUNNER_SOCK", sockPath)
	t.Setenv("ORBIT_DELEGATE_TOKEN", "tok-bus-cli")

	var out, errBuf bytes.Buffer
	if err := run(context.Background(), []string{"bus", "say", "--to", "user", "--body", "mid-turn hello"}, &out, &errBuf); err != nil {
		t.Fatalf("h8o bus say (socket) failed: %v stderr=%s", err, errBuf.String())
	}
	var sockResp map[string]any
	if err := json.Unmarshal(out.Bytes(), &sockResp); err != nil || sockResp["via"] != "socket" {
		t.Fatalf("expected socket response, got: %s", out.String())
	}
	mu.Lock()
	if lastSockAction != "bus-say" || lastSockBody["to"] != "user" || lastSockBody["body"] != "mid-turn hello" {
		t.Fatalf("unexpected socket call: action=%q body=%+v", lastSockAction, lastSockBody)
	}
	mu.Unlock()

	// 1b. h8o bus say --edit-of forwards edit_of over Runner Socket and rejects non-user targets.
	out.Reset()
	errBuf.Reset()
	if err := run(context.Background(), []string{"bus", "say", "--to", "user", "--edit-of", "evt_orig_1", "--end", "--body", "edited hello"}, &out, &errBuf); err != nil {
		t.Fatalf("h8o bus say --edit-of failed: %v stderr=%s", err, errBuf.String())
	}
	mu.Lock()
	if lastSockAction != "bus-say" || lastSockBody["edit_of"] != "evt_orig_1" || lastSockBody["end"] != true || lastSockBody["body"] != "edited hello" {
		t.Fatalf("unexpected socket --edit-of call: action=%q body=%+v", lastSockAction, lastSockBody)
	}
	mu.Unlock()
	if err := run(context.Background(), []string{"bus", "say", "--to", "tsk_other", "--edit-of", "evt_orig_1", "--body", "bad"}, &out, &errBuf); err == nil {
		t.Fatal("expected --edit-of with non-user --to to fail")
	}

	// 1c. h8o bus say --detail supports detail-only and body+detail over Runner Socket, and rejects non-user targets.
	out.Reset()
	errBuf.Reset()
	if err := run(context.Background(), []string{"bus", "say", "--to", " USER ", "--detail", "| K | V |\n| - | - |", "--end"}, &out, &errBuf); err != nil {
		t.Fatalf("h8o bus say --detail (detail-only) failed: %v stderr=%s", err, errBuf.String())
	}
	mu.Lock()
	if lastSockAction != "bus-say" || lastSockBody["to"] != "user" || lastSockBody["detail"] != "| K | V |\n| - | - |" || lastSockBody["end"] != true {
		t.Fatalf("unexpected socket --detail call: action=%q body=%+v", lastSockAction, lastSockBody)
	}
	if _, hasBody := lastSockBody["body"]; hasBody {
		t.Fatalf("expected omitted body on detail-only CLI call, got %+v", lastSockBody)
	}
	mu.Unlock()
	if err := run(context.Background(), []string{"bus", "say", "--to", "tsk_other", "--detail", "bad"}, &out, &errBuf); err == nil {
		t.Fatal("expected --detail with non-user --to to fail")
	}

	// 1d. Explicit --detail "" with --edit-of sends "detail":"" to clear detail, while omitting --detail omits key.
	out.Reset()
	errBuf.Reset()
	if err := run(context.Background(), []string{"bus", "say", "--to", "user", "--edit-of", "evt_orig_1", "--body", "cleared detail", "--detail", ""}, &out, &errBuf); err != nil {
		t.Fatalf("h8o bus say --edit-of --detail '' failed: %v stderr=%s", err, errBuf.String())
	}
	mu.Lock()
	if detVal, hasDet := lastSockBody["detail"]; !hasDet || detVal != "" || lastSockBody["edit_of"] != "evt_orig_1" {
		t.Fatalf("expected explicit empty detail='' in payload, got %+v", lastSockBody)
	}
	mu.Unlock()
	out.Reset()
	errBuf.Reset()
	if err := run(context.Background(), []string{"bus", "say", "--to", "user", "--edit-of", "evt_orig_1", "--body", "kept detail"}, &out, &errBuf); err != nil {
		t.Fatalf("h8o bus say --edit-of without --detail failed: %v stderr=%s", err, errBuf.String())
	}
	mu.Lock()
	if _, hasDet := lastSockBody["detail"]; hasDet {
		t.Fatalf("expected omitted detail key when --detail not passed, got %+v", lastSockBody)
	}
	mu.Unlock()

	// 1e. --spoken and repeatable / JSON --item support (preserving commas inside natural sentences).
	out.Reset()
	errBuf.Reset()
	if err := run(context.Background(), []string{"bus", "say", "--to", "user", "--body", "你好", "--spoken", "こんにちは"}, &out, &errBuf); err != nil {
		t.Fatalf("h8o bus say --spoken failed: %v stderr=%s", err, errBuf.String())
	}
	mu.Lock()
	if lastSockBody["spoken"] != "こんにちは" || lastSockBody["body"] != "你好" {
		t.Fatalf("unexpected --spoken payload: %+v", lastSockBody)
	}
	mu.Unlock()
	if err := run(context.Background(), []string{"bus", "say", "--to", "tsk_other", "--body", "hi", "--spoken", "hi"}, &out, &errBuf); err == nil {
		t.Fatal("expected --spoken with non-user --to to fail")
	}

	out.Reset()
	errBuf.Reset()
	if err := run(context.Background(), []string{"bus", "say", "--to", "user", "--item", "First, check logs", "--item", "Second step", "--end"}, &out, &errBuf); err != nil {
		t.Fatalf("h8o bus say repeatable --item failed: %v stderr=%s", err, errBuf.String())
	}
	mu.Lock()
	gotItems, _ := lastSockBody["items"].([]any)
	if len(gotItems) != 2 || gotItems[0] != "First, check logs" || gotItems[1] != "Second step" || lastSockBody["end"] != true {
		t.Fatalf("unexpected repeatable --item payload: %+v", lastSockBody)
	}
	mu.Unlock()

	out.Reset()
	errBuf.Reset()
	if err := run(context.Background(), []string{"bus", "say", "--to", "user", "--item", `["JSON one, ok","JSON two"]`}, &out, &errBuf); err != nil {
		t.Fatalf("h8o bus say JSON --item failed: %v stderr=%s", err, errBuf.String())
	}
	mu.Lock()
	gotItems, _ = lastSockBody["items"].([]any)
	if len(gotItems) != 2 || gotItems[0] != "JSON one, ok" || gotItems[1] != "JSON two" {
		t.Fatalf("unexpected JSON --item payload: %+v", lastSockBody)
	}
	mu.Unlock()

	for _, badArgs := range [][]string{
		{"bus", "say", "--to", "tsk_other", "--item", "bad"},
		{"bus", "say", "--to", "user", "--edit-of", "evt_1", "--item", "bad"},
		{"bus", "say", "--to", "user", "--detail", "tbl", "--item", "bad"},
		{"bus", "say", "--to", "user", "--item", `["1","2","3","4","5","6","7","8","9"]`},
	} {
		if err := run(context.Background(), badArgs, &out, &errBuf); err == nil {
			t.Fatalf("expected error for invalid args %v", badArgs)
		}
	}

	// 2. Explicit --hub overrides socket mode and calls Hub REST /api/v1/bus/*.
	out.Reset()
	errBuf.Reset()
	if err := run(context.Background(), []string{"bus", "status", "--hub", hubSrv.URL}, &out, &errBuf); err != nil {
		t.Fatalf("h8o bus status failed: %v stderr=%s", err, errBuf.String())
	}
	var hubResp map[string]any
	if err := json.Unmarshal(out.Bytes(), &hubResp); err != nil || hubResp["via"] != "hub" {
		t.Fatalf("expected hub response, got: %s", out.String())
	}
	mu.Lock()
	if lastHubPath != "GET /api/v1/bus/status" {
		t.Fatalf("unexpected hub path: %q", lastHubPath)
	}
	mu.Unlock()

	// 3. Outside Runner session -> routes via Hub REST, and --detail/--spoken/--item reject outside live session.
	t.Setenv("ORBIT_RUNNER_SOCK", "")
	t.Setenv("ORBIT_DELEGATE_TOKEN", "")
	for _, offlineArgs := range [][]string{
		{"bus", "say", "--to", "user", "--detail", "offline detail"},
		{"bus", "say", "--to", "user", "--body", "hi", "--spoken", "hello"},
		{"bus", "say", "--to", "user", "--item", "offline item"},
	} {
		if err := run(context.Background(), offlineArgs, &out, &errBuf); err == nil || !strings.Contains(err.Error(), "live session") {
			t.Fatalf("expected %v outside live session to fail with live session error, got %v", offlineArgs, err)
		}
	}
	out.Reset()
	errBuf.Reset()
	if err := run(context.Background(), []string{"bus", "ingest", "--hub", hubSrv.URL, "--topic", "webhook:ci", "--title", "green"}, &out, &errBuf); err != nil {
		t.Fatalf("h8o bus ingest failed: %v stderr=%s", err, errBuf.String())
	}
	mu.Lock()
	if lastHubPath != "POST /api/v1/bus/ingest" {
		t.Fatalf("unexpected hub ingest path: %q", lastHubPath)
	}
	mu.Unlock()
}

func TestBusCLI_HookCheckFailOpenAndFormats(t *testing.T) {
	// 1. Missing env -> exit nil + 0 bytes stdout.
	t.Setenv("ORBIT_RUNNER_SOCK", "")
	t.Setenv("ORBIT_DELEGATE_TOKEN", "")
	var out, errBuf bytes.Buffer
	if err := run(context.Background(), []string{"bus", "hook-check"}, &out, &errBuf); err != nil {
		t.Fatalf("expected nil error without env, got: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected 0 stdout bytes without env, got %q", out.String())
	}

	// 2. Non-existent socket -> fail-open (exit nil + 0 bytes stdout).
	t.Setenv("ORBIT_RUNNER_SOCK", filepath.Join(t.TempDir(), "missing.sock"))
	t.Setenv("ORBIT_DELEGATE_TOKEN", "tok")
	out.Reset()
	if err := run(context.Background(), []string{"bus", "hook-check"}, &out, &errBuf); err != nil {
		t.Fatalf("expected nil error on missing socket, got: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected 0 stdout bytes on missing socket, got %q", out.String())
	}

	// 3. Slow socket (>250ms) -> hard-timeout <= 150ms fail-open!
	sockDir, err := os.MkdirTemp("", "h8ocli*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "h.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	})

	var mu sync.Mutex
	mode := "slow"
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		m := mode
		mu.Unlock()
		switch m {
		case "slow":
			select {
			case <-time.After(400 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusOK)
		case "none":
			_ = json.NewEncoder(w).Encode(map[string]any{"should_remind": false, "unread_count": 0})
		case "remind":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"should_remind": true,
				"unread_count":  2,
				"reminder":      "You have 2 unread bus message(s). Call bus_read.",
			})
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	t.Setenv("ORBIT_RUNNER_SOCK", sockPath)
	t.Setenv("ORBIT_DELEGATE_TOKEN", "tok")

	start := time.Now()
	out.Reset()
	if err := run(context.Background(), []string{"bus", "hook-check", "--timeout", "5s"}, &out, &errBuf); err != nil {
		t.Fatalf("expected fail-open nil error on slow socket, got: %v", err)
	}
	elapsed := time.Since(start)
	if out.Len() != 0 {
		t.Fatalf("expected 0 stdout bytes on timeout, got %q", out.String())
	}
	if elapsed > 350*time.Millisecond {
		t.Fatalf("expected <=150ms clamped timeout, took %v", elapsed)
	}

	// 4. should_remind=false -> 0 bytes stdout.
	mu.Lock()
	mode = "none"
	mu.Unlock()
	out.Reset()
	if err := run(context.Background(), []string{"bus", "hook-check"}, &out, &errBuf); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected 0 stdout bytes when should_remind=false, got %q", out.String())
	}

	// 5. should_remind=true in text and claude-hook formats.
	mu.Lock()
	mode = "remind"
	mu.Unlock()
	out.Reset()
	if err := run(context.Background(), []string{"bus", "hook-check", "--format", "text"}, &out, &errBuf); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "You have 2 unread bus message(s). Call bus_read." {
		t.Fatalf("unexpected text reminder: %q", out.String())
	}

	out.Reset()
	if err := run(context.Background(), []string{"bus", "hook-check", "--format", "claude-hook"}, &out, &errBuf); err != nil {
		t.Fatal(err)
	}
	var hookJSON struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out.Bytes(), &hookJSON); err != nil {
		t.Fatalf("decode claude-hook JSON: %v (raw=%q)", err, out.String())
	}
	if hookJSON.HookSpecificOutput.HookEventName != "PostToolUse" || hookJSON.HookSpecificOutput.AdditionalContext != "You have 2 unread bus message(s). Call bus_read." {
		t.Fatalf("unexpected claude-hook payload: %+v", hookJSON)
	}

	// 6. Tokenless PostToolUse hook-check (ORBIT_RUNNER_SOCK set, ORBIT_DELEGATE_TOKEN empty)
	//    MUST send cwd to Runner Socket and output reminder cleanly.
	var gotCWD string
	var gotTok string
	cwdSockDir, err := os.MkdirTemp("", "h8ohook*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(cwdSockDir) })
	cwdSock := filepath.Join(cwdSockDir, "h.sock")
	cwdLn, err := net.Listen("unix", cwdSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cwdLn.Close()
		_ = os.Remove(cwdSock)
	})
	cwdSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		gotTok = r.Header.Get("X-Orbit-Delegate-Token")
		gotCWD, _ = body["cwd"].(string)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"should_remind": true,
			"unread_count":  1,
			"reminder":      "tokenless hook reminder",
		})
	})}
	go func() { _ = cwdSrv.Serve(cwdLn) }()
	t.Cleanup(func() { _ = cwdSrv.Close() })

	t.Setenv("ORBIT_RUNNER_SOCK", cwdSock)
	t.Setenv("ORBIT_DELEGATE_TOKEN", "")
	out.Reset()
	if err := run(context.Background(), []string{"bus", "hook-check", "--format", "text"}, &out, &errBuf); err != nil {
		t.Fatalf("tokenless hook-check failed: %v", err)
	}
	if strings.TrimSpace(out.String()) != "tokenless hook reminder" {
		t.Fatalf("expected tokenless hook reminder, got %q", out.String())
	}
	mu.Lock()
	if gotTok != "" || gotCWD == "" {
		t.Fatalf("expected empty delegate token and non-empty cwd, got tok=%q cwd=%q", gotTok, gotCWD)
	}
	mu.Unlock()
}

func TestCLI_BusPresenceFanoutAndTasksQueue(t *testing.T) {
	var mu sync.Mutex
	type reqRec struct {
		Method string
		Path   string
		Body   map[string]any
	}
	var seen []reqRec

	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seen = append(seen, reqRec{Method: r.Method, Path: r.URL.Path, Body: body})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/bus/presence":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "online", "note": "", "updatedAt": 100})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/bus/presence":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": body["status"], "note": body["note"], "updatedAt": 200})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/bus/say":
			_ = json.NewEncoder(w).Encode(map[string]any{"fanout": true, "selector": body["to"], "wake": body["wake"]})
		case r.Method == http.MethodGet && r.URL.Path == "/api/tasks/tsk_1/queue":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"inputId": "inp_1", "taskId": "tsk_1", "position": 1, "source": "human", "kind": "followup", "body": "next step"},
				},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/tasks/tsk_1/queue/inp_1":
			_ = json.NewEncoder(w).Encode(map[string]any{"deleted": true, "inputId": "inp_1"})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/tasks/tsk_1/queue/inp_2":
			_ = json.NewEncoder(w).Encode(map[string]any{"inputId": "inp_2", "body": body["body"]})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer hubSrv.Close()

	t.Setenv("ORBIT_RUNNER_SOCK", "")
	t.Setenv("ORBIT_DELEGATE_TOKEN", "")

	var out, errBuf bytes.Buffer
	// 1. GET presence
	if err := run(context.Background(), []string{"bus", "presence", "--hub", hubSrv.URL}, &out, &errBuf); err != nil {
		t.Fatalf("bus presence get failed: %v stderr=%s", err, errBuf.String())
	}
	if !strings.Contains(out.String(), `"online"`) {
		t.Fatalf("expected online presence JSON, got %s", out.String())
	}

	// 2. PUT presence
	out.Reset()
	errBuf.Reset()
	if err := run(context.Background(), []string{"bus", "presence", "sleeping", "--note", "quiet hours", "--hub", hubSrv.URL}, &out, &errBuf); err != nil {
		t.Fatalf("bus presence set failed: %v stderr=%s", err, errBuf.String())
	}
	if !strings.Contains(out.String(), `"sleeping"`) || !strings.Contains(out.String(), `"quiet hours"`) {
		t.Fatalf("unexpected presence set output: %s", out.String())
	}

	// 3. bus say with --wake and --claim-check
	out.Reset()
	errBuf.Reset()
	if err := run(context.Background(), []string{"bus", "say", "--hub", hubSrv.URL, "--to", "@all", "--body", "release freeze", "--wake", "--claim-check", `{"delivery_id":"dlv_9"}`}, &out, &errBuf); err != nil {
		t.Fatalf("bus say fanout failed: %v stderr=%s", err, errBuf.String())
	}

	// 4. tasks queue list / withdraw / replace
	out.Reset()
	errBuf.Reset()
	if err := run(context.Background(), []string{"tasks", "queue", "list", "tsk_1", "--hub", hubSrv.URL}, &out, &errBuf); err != nil {
		t.Fatalf("tasks queue list failed: %v stderr=%s", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "inp_1") || !strings.Contains(out.String(), "next step") {
		t.Fatalf("unexpected queue list output: %s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if err := run(context.Background(), []string{"tasks", "queue", "withdraw", "tsk_1", "inp_1", "--hub", hubSrv.URL}, &out, &errBuf); err != nil {
		t.Fatalf("tasks queue withdraw failed: %v stderr=%s", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "Withdrawn queued input inp_1") {
		t.Fatalf("unexpected withdraw output: %s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if err := run(context.Background(), []string{"tasks", "queue", "replace", "tsk_1", "inp_2", "--message", "revised task", "--hub", hubSrv.URL}, &out, &errBuf); err != nil {
		t.Fatalf("tasks queue replace failed: %v stderr=%s", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "Replaced queued input inp_2") {
		t.Fatalf("unexpected replace output: %s", out.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 6 {
		t.Fatalf("expected 6 hub requests, got %d: %+v", len(seen), seen)
	}
	cc, _ := seen[2].Body["claim_check"].(map[string]any)
	if seen[2].Body["wake"] != true || cc["delivery_id"] != "dlv_9" {
		t.Fatalf("unexpected bus say payload: %+v", seen[2].Body)
	}
	if seen[5].Method != http.MethodPatch || seen[5].Body["body"] != "revised task" {
		t.Fatalf("unexpected replace payload: %+v", seen[5])
	}
}

func TestCLI_BusAgyHook(t *testing.T) {
	sockDir, err := os.MkdirTemp("", "h8oagy*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "r.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	})

	var mu sync.Mutex
	hits := 0
	whoamiHits := 0
	var lastWhoamiCWD string
	mode := "items"
	whoamiMode := "matched"
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/in-turn/agy-drain":
			mu.Lock()
			hits++
			m := mode
			mu.Unlock()
			switch m {
			case "slow":
				select {
				case <-time.After(400 * time.Millisecond):
				case <-r.Context().Done():
				}
				return
			case "empty":
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]string{
						{"source": "human", "body": "focus on auth.go"},
						{"source": "bus", "body": "[来自 worker 的实时消息]: tests green"},
					},
				})
			}
		case "/delegate/whoami":
			var reqBody map[string]string
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			mu.Lock()
			whoamiHits++
			lastWhoamiCWD = reqBody["cwd"]
			wm := whoamiMode
			mu.Unlock()
			switch wm {
			case "slow":
				select {
				case <-time.After(400 * time.Millisecond):
				case <-r.Context().Done():
				}
				return
			case "unmatched":
				_ = json.NewEncoder(w).Encode(map[string]any{"matched": false})
			case "error":
				w.WriteHeader(http.StatusInternalServerError)
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"matched":    true,
					"task_id":    "tsk_active_1",
					"attempt_id": "att_active_1",
					"project_id": "demo-app",
				})
			}
		default:
			http.NotFound(w, r)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	t.Setenv("ORBIT_RUNNER_SOCK", sockPath)

	// 1. PreInvocation invocationNum=0 must be a local no-op without hitting socket.
	var out bytes.Buffer
	if err := runBusAgyHook(context.Background(), nil, strings.NewReader(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv_1"}`), &out); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("expected {} for invocationNum=0, got %q", out.String())
	}
	mu.Lock()
	if hits != 0 {
		t.Fatalf("expected 0 socket hits for invocationNum=0, got %d", hits)
	}
	mu.Unlock()

	// 2. PreInvocation invocationNum>=1 returns injectSteps.
	out.Reset()
	if err := runBusAgyHook(context.Background(), nil, strings.NewReader(`{"hookEventName":"PreInvocation","invocationNum":1,"conversationId":"conv_1"}`), &out); err != nil {
		t.Fatal(err)
	}
	var preOut struct {
		InjectSteps []struct {
			UserMessage string `json:"userMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal(out.Bytes(), &preOut); err != nil || len(preOut.InjectSteps) != 2 || preOut.InjectSteps[0].UserMessage != "focus on auth.go" {
		t.Fatalf("unexpected PreInvocation output: %q err=%v", out.String(), err)
	}

	// 3. Stop NO_TOOL_CALL returns decision=continue.
	out.Reset()
	if err := runBusAgyHook(context.Background(), nil, strings.NewReader(`{"hookEventName":"Stop","terminationReason":"NO_TOOL_CALL","conversationId":"conv_1"}`), &out); err != nil {
		t.Fatal(err)
	}
	var stopOut struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal(out.Bytes(), &stopOut); err != nil || stopOut.Decision != "continue" || !strings.Contains(stopOut.Reason, "focus on auth.go") {
		t.Fatalf("unexpected Stop output: %q err=%v", out.String(), err)
	}

	// 4. Slow socket clamps to <=150ms and fails open with {}.
	mu.Lock()
	mode = "slow"
	mu.Unlock()
	out.Reset()
	start := time.Now()
	if err := runBusAgyHook(context.Background(), []string{"--timeout", "5s"}, strings.NewReader(`{"hookEventName":"PreInvocation","invocationNum":2}`), &out); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "{}" || time.Since(start) > 350*time.Millisecond {
		t.Fatalf("expected <=150ms fail-open {}, got %q in %v", out.String(), time.Since(start))
	}

	// 5. PreToolUse denies hidden host subagent/swarm/schedule tools strictly when /delegate/whoami matches.
	for _, tc := range []struct {
		tool       string
		wantGuides []string
	}{
		{"invoke_subagent", []string{"orbit_spawn_child"}},
		{"define_subagent", []string{"orbit_spawn_child"}},
		{"swarm", []string{"orbit_spawn_child"}},
		{"schedule", []string{"bus_subscribe", "webhook:", "add_rss", "github:", `action="cron"`, "bus_schedule"}},
	} {
		out.Reset()
		in := `{"hookEventName":"PreToolUse","cwd":"/home/orbit/wt/demo","toolCall":{"id":"tc_1","name":"` + tc.tool + `"}}`
		if err := runBusAgyHook(context.Background(), nil, strings.NewReader(in), &out); err != nil {
			t.Fatalf("PreToolUse %s failed: %v", tc.tool, err)
		}
		var denyOut struct {
			Decision string `json:"decision"`
			Reason   string `json:"reason"`
		}
		if err := json.Unmarshal(out.Bytes(), &denyOut); err != nil || denyOut.Decision != "deny" {
			t.Fatalf("PreToolUse %s expected deny, got %q err=%v", tc.tool, out.String(), err)
		}
		for _, wantGuide := range tc.wantGuides {
			if !strings.Contains(denyOut.Reason, wantGuide) {
				t.Fatalf("PreToolUse %s expected reason to contain %q, got %q", tc.tool, wantGuide, denyOut.Reason)
			}
		}
		mu.Lock()
		gotCWD := lastWhoamiCWD
		mu.Unlock()
		if gotCWD != "/home/orbit/wt/demo" {
			t.Fatalf("PreToolUse %s expected whoami cwd=/home/orbit/wt/demo, got %q", tc.tool, gotCWD)
		}
	}

	// 6. PreToolUse ignores unguarded tools locally without hitting /delegate/whoami.
	mu.Lock()
	hitsBeforeUnguarded := whoamiHits
	mu.Unlock()
	out.Reset()
	if err := runBusAgyHook(context.Background(), nil, strings.NewReader(`{"hookEventName":"PreToolUse","cwd":"/home/orbit/wt/demo","toolCall":{"id":"tc_2","name":"run_command"}}`), &out); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("expected {} for unguarded tool, got %q", out.String())
	}
	mu.Lock()
	if whoamiHits != hitsBeforeUnguarded {
		t.Fatalf("unguarded tool must not hit /delegate/whoami (before=%d after=%d)", hitsBeforeUnguarded, whoamiHits)
	}
	mu.Unlock()

	// 7. PreToolUse strictly fails open ({}) on unmatched whoami, server error, slow timeout, unreachable/absent socket.
	for _, wm := range []string{"unmatched", "error", "slow"} {
		mu.Lock()
		whoamiMode = wm
		mu.Unlock()
		out.Reset()
		start := time.Now()
		in := `{"hookEventName":"PreToolUse","cwd":"/home/orbit/other","toolCall":{"id":"tc_3","name":"invoke_subagent"}}`
		if err := runBusAgyHook(context.Background(), []string{"--timeout", "5s"}, strings.NewReader(in), &out); err != nil {
			t.Fatalf("PreToolUse whoami=%s returned error: %v", wm, err)
		}
		if strings.TrimSpace(out.String()) != "{}" {
			t.Fatalf("PreToolUse whoami=%s must fail open with {}, got %q", wm, out.String())
		}
		if wm == "slow" && time.Since(start) > 350*time.Millisecond {
			t.Fatalf("PreToolUse slow whoami exceeded clamped <=150ms timeout: %v", time.Since(start))
		}
	}
	for _, badSock := range []string{"", "none", filepath.Join(t.TempDir(), "missing.sock")} {
		t.Setenv("ORBIT_RUNNER_SOCK", badSock)
		out.Reset()
		in := `{"hookEventName":"PreToolUse","cwd":"/home/orbit/wt/demo","toolCall":{"id":"tc_4","name":"swarm"}}`
		if err := runBusAgyHook(context.Background(), nil, strings.NewReader(in), &out); err != nil {
			t.Fatalf("PreToolUse sock=%q returned error: %v", badSock, err)
		}
		if strings.TrimSpace(out.String()) != "{}" {
			t.Fatalf("PreToolUse sock=%q must fail open with {}, got %q", badSock, out.String())
		}
	}
}

func TestCLI_BusGitHubAndUnifiedSubscribeCommands(t *testing.T) {
	sockDir, err := os.MkdirTemp("", "h8oghcli*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "r.sock")

	type reqRec struct {
		Method string
		Path   string
		Body   map[string]any
	}
	var mu sync.Mutex
	var sockCalls []reqRec
	var hubCalls []reqRec

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	})
	sockMux := http.NewServeMux()
	for _, act := range []string{"bus-subscribe", "bus-schedule"} {
		a := act
		sockMux.HandleFunc("/delegate/"+a, func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			sockCalls = append(sockCalls, reqRec{Method: r.Method, Path: "/delegate/" + a, Body: body})
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"via": "socket", "action": a})
		})
	}
	sockSrv := &http.Server{Handler: sockMux}
	go func() { _ = sockSrv.Serve(ln) }()
	t.Cleanup(func() { _ = sockSrv.Close() })

	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		hubCalls = append(hubCalls, reqRec{Method: r.Method, Path: r.URL.Path, Body: body})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "path": r.URL.Path})
	}))
	defer hubSrv.Close()

	// 1. Inside Runner session: h8o bus sub add-github / cron / unsubscribe --schedule-id / cancel-cron / sched.
	t.Setenv("ORBIT_RUNNER_SOCK", sockPath)
	t.Setenv("ORBIT_DELEGATE_TOKEN", "tok-gh-cli")

	var out, errBuf bytes.Buffer
	for _, args := range [][]string{
		{"bus", "sub", "add-github", "--repo", "example-org/orbit-app", "--events", "workflow_runs,pulls", "--wake-mode", "always"},
		{"bus", "sub", "cron", "--cron", "0 9 * * *", "--body", "morning patrol"},
		{"bus", "sub", "unsubscribe", "--schedule-id", "sch_101"},
		{"bus", "sub", "cancel-cron", "--schedule-id", "sch_102"},
		{"bus", "sched", "create", "--delay-sec", "60", "--body", "legacy alias"},
	} {
		out.Reset()
		errBuf.Reset()
		if err := run(context.Background(), args, &out, &errBuf); err != nil {
			t.Fatalf("h8o %v failed: %v stderr=%s", args, err, errBuf.String())
		}
	}

	mu.Lock()
	if len(sockCalls) != 5 {
		t.Fatalf("expected 5 socket calls, got %d: %+v", len(sockCalls), sockCalls)
	}
	evs, _ := sockCalls[0].Body["events"].([]any)
	if sockCalls[0].Path != "/delegate/bus-subscribe" || sockCalls[0].Body["action"] != "add_github" || sockCalls[0].Body["repo"] != "example-org/orbit-app" || len(evs) != 2 {
		t.Fatalf("unexpected sub add-github call: %+v", sockCalls[0])
	}
	if sockCalls[1].Path != "/delegate/bus-schedule" || sockCalls[1].Body["action"] != "create" || sockCalls[1].Body["rule_kind"] != "cron" || sockCalls[1].Body["cron_expr"] != "0 9 * * *" {
		t.Fatalf("unexpected sub cron call: %+v", sockCalls[1])
	}
	if sockCalls[2].Path != "/delegate/bus-schedule" || sockCalls[2].Body["action"] != "cancel" || sockCalls[2].Body["schedule_id"] != "sch_101" {
		t.Fatalf("unexpected sub unsubscribe --schedule-id call: %+v", sockCalls[2])
	}
	if sockCalls[3].Path != "/delegate/bus-schedule" || sockCalls[3].Body["action"] != "cancel" || sockCalls[3].Body["schedule_id"] != "sch_102" {
		t.Fatalf("unexpected sub cancel-cron call: %+v", sockCalls[3])
	}
	if sockCalls[4].Path != "/delegate/bus-schedule" || sockCalls[4].Body["action"] != "create" || sockCalls[4].Body["rule_kind"] != "once" {
		t.Fatalf("unexpected sched alias call: %+v", sockCalls[4])
	}
	mu.Unlock()

	// 2. h8o bus github (and gh alias): list / upsert / poll-now / delete + sessionless bus sub list against Hub REST.
	t.Setenv("ORBIT_RUNNER_SOCK", "")
	t.Setenv("ORBIT_DELEGATE_TOKEN", "")
	t.Setenv("ORBIT_TASK_ID", "")
	for _, args := range [][]string{
		{"bus", "github", "list", "--hub", hubSrv.URL},
		{"bus", "gh", "upsert", "--hub", hubSrv.URL, "--source", "orbit-ci", "--repo", "example-org/orbit-app", "--events", "workflow_runs,releases", "--branch-filter", "master", "--workflow-filter", "CI", "--poll-interval-sec", "45", "--disabled"},
		{"bus", "github", "poll-now", "--hub", hubSrv.URL, "--source", "orbit-ci"},
		{"bus", "gh", "delete", "--hub", hubSrv.URL, "--source", "orbit-ci"},
		{"bus", "sub", "list", "--hub", hubSrv.URL},
	} {
		out.Reset()
		errBuf.Reset()
		if err := run(context.Background(), args, &out, &errBuf); err != nil {
			t.Fatalf("h8o %v failed: %v stderr=%s", args, err, errBuf.String())
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(hubCalls) != 5 {
		t.Fatalf("expected 5 hub calls, got %d: %+v", len(hubCalls), hubCalls)
	}
	if hubCalls[0].Method != http.MethodGet || hubCalls[0].Path != "/api/v1/bus/github" {
		t.Fatalf("unexpected github list call: %+v", hubCalls[0])
	}
	ghEvs, _ := hubCalls[1].Body["events"].([]any)
	if hubCalls[1].Method != http.MethodPost || hubCalls[1].Path != "/api/v1/bus/github" ||
		hubCalls[1].Body["source_id"] != "orbit-ci" || hubCalls[1].Body["repo"] != "example-org/orbit-app" ||
		hubCalls[1].Body["branch_filter"] != "master" || hubCalls[1].Body["workflow_filter"] != "CI" ||
		hubCalls[1].Body["enabled"] != false || len(ghEvs) != 2 {
		t.Fatalf("unexpected github upsert call: %+v", hubCalls[1])
	}
	if hubCalls[2].Method != http.MethodPost || hubCalls[2].Path != "/api/v1/bus/github" ||
		hubCalls[2].Body["action"] != "poll_now" || hubCalls[2].Body["source_id"] != "orbit-ci" {
		t.Fatalf("unexpected github poll-now call: %+v", hubCalls[2])
	}
	if hubCalls[3].Method != http.MethodDelete || hubCalls[3].Path != "/api/v1/bus/github/orbit-ci" {
		t.Fatalf("unexpected github delete call: %+v", hubCalls[3])
	}
	if hubCalls[4].Method != http.MethodPost || hubCalls[4].Path != "/api/v1/bus/subscribe" ||
		hubCalls[4].Body["action"] != "list" || hubCalls[4].Body["mailbox_id"] != nil {
		t.Fatalf("unexpected sessionless bus sub list call: %+v", hubCalls[4])
	}
}
