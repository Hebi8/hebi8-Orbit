package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestClassifyNormalizedToolKind(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		acpKind   acp.ToolKind
		toolName  string
		title     string
		rawInput  string
		isMCPMeta bool
		want      string
	}{
		{
			name:     "agy read_file",
			acpKind:  acp.ToolKindRead,
			toolName: "read_file",
			title:    "Read web/src/index.css",
			want:     "read",
		},
		{
			name:     "agy edit_file",
			acpKind:  acp.ToolKindEdit,
			toolName: "edit_file",
			title:    "Edit web/src/session/Segments.tsx",
			want:     "edit",
		},
		{
			name:     "claude bash command",
			acpKind:  acp.ToolKindExecute,
			toolName: "Bash",
			title:    "Run tests",
			rawInput: `{"command":"go test ./..."}`,
			want:     "execute",
		},
		{
			name:      "codex nameless MCP with ToolKindExecute stays other",
			acpKind:   acp.ToolKindExecute,
			toolName:  "",
			title:     "bus_read",
			rawInput:  `{"server":"orbit1234","tool":"bus_read","arguments":{"limit":20}}`,
			isMCPMeta: true,
			want:      "other",
		},
		{
			name:      "codex nameless MCP collab tool becomes collab",
			acpKind:   acp.ToolKindExecute,
			toolName:  "",
			title:     "orbit_spawn_child",
			rawInput:  `{"server":"orbit1234","tool":"orbit_spawn_child","arguments":{"goal":"audit"}}`,
			isMCPMeta: true,
			want:      "collab",
		},
		{
			name:     "agy call_mcp_tool collab becomes collab",
			acpKind:  acp.ToolKindExecute,
			toolName: "call_mcp_tool",
			rawInput: `{"ServerName":"orbit9999","ToolName":"orbit_send_child","Arguments":{"taskId":"tsk_1"}}`,
			want:     "collab",
		},
		{
			name:     "agy call_mcp_tool h8s becomes other",
			acpKind:  acp.ToolKindExecute,
			toolName: "call_mcp_tool",
			rawInput: `{"ServerName":"hebi8-spine","ToolName":"h8s_recall","Arguments":{"query":"orbit"}}`,
			want:     "other",
		},
		{
			name:     "claude prefixed mcp bus tool becomes other",
			acpKind:  acp.ToolKindExecute,
			toolName: "mcp__orbit123__bus_say",
			rawInput: `{"to":"user","body":"hello"}`,
			want:     "other",
		},
		{
			name:     "claude prefixed mcp spawn child becomes collab",
			acpKind:  acp.ToolKindExecute,
			toolName: "mcp__orbit123__orbit_spawn_child",
			rawInput: `{"goal":"verify"}`,
			want:     "collab",
		},
		{
			name:      "mcp tool carrying explicit shell command still classifies as execute",
			acpKind:   acp.ToolKindExecute,
			toolName:  "mcp_dev_shell",
			rawInput:  `{"command":"uname -a"}`,
			isMCPMeta: true,
			want:      "execute",
		},
		{
			name:     "native swarm and invoke_subagent classify as collab",
			acpKind:  acp.ToolKindOther,
			toolName: "invoke_subagent",
			want:     "collab",
		},
		{
			name:     "search tool classifies as search",
			acpKind:  acp.ToolKindSearch,
			toolName: "grep_search",
			want:     "search",
		},
		{
			name:     "fetch tool classifies as fetch",
			acpKind:  acp.ToolKindFetch,
			toolName: "search_web",
			want:     "fetch",
		},
		{
			name:      "explicit ToolKindRead with is_mcp_tool_call stays read",
			acpKind:   acp.ToolKindRead,
			toolName:  "mcp_fs_read_file",
			title:     "Read file 'src/main.ts'",
			isMCPMeta: true,
			want:      "read",
		},
		{
			name:     "read tool reading file named editor.go stays read",
			acpKind:  "",
			toolName: "read_file",
			title:    "internal/editor.go",
			want:     "read",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var inMap map[string]any
			if tc.rawInput != "" {
				inMap, _ = decodeJSONObject(json.RawMessage(tc.rawInput))
			}
			got := classifyNormalizedToolKind(tc.acpKind, tc.toolName, tc.title, inMap, tc.isMCPMeta)
			if got != tc.want {
				t.Fatalf("classifyNormalizedToolKind() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEnrichToolCallPayloadReadNeverDumpsBody(t *testing.T) {
	t.Parallel()

	bigBody := strings.Repeat("secret line content from source file\n", 400)
	line10 := int64(10)
	name := "read_file"
	tc := &acp.SessionUpdateToolCall{
		ToolCallId: "tc_read_ok",
		Kind:       acp.ToolKindRead,
		Name:       &name,
		Title:      "web/src/index.css",
		Status:     acp.ToolCallStatusCompleted,
		Locations: []acp.ToolCallLocation{
			{Path: "/repo/web/src/index.css", Line: &line10},
		},
		RawInput:  json.RawMessage(`{"Path":"/repo/web/src/index.css","StartLine":10,"EndLine":55}`),
		RawOutput: json.RawMessage(fmt.Sprintf(`{"content":%q}`, bigBody)),
		Content: []acp.ToolCallContent{
			acp.ToolContent(acp.TextBlock(bigBody)),
		},
	}

	payload := map[string]any{"toolCallId": "tc_read_ok"}
	enrichToolCallPayload(payload, tc, nil)

	if payload["kind"] != "read" {
		t.Fatalf("kind = %v, want read", payload["kind"])
	}
	if _, hasOutput := payload["output"]; hasOutput {
		t.Fatalf("completed read MUST NOT emit output, got %v", payload["output"])
	}
	if _, hasArgs := payload["args"]; hasArgs {
		t.Fatalf("read with only path/line args should omit redundant args, got %v", payload["args"])
	}
	locs, ok := payload["locations"].([]map[string]any)
	if !ok || len(locs) != 1 {
		t.Fatalf("locations = %#v, want 1 item", payload["locations"])
	}
	if locs[0]["path"] != "/repo/web/src/index.css" || locs[0]["line"] != 10 || locs[0]["endLine"] != 55 {
		t.Fatalf("unexpected enriched location: %#v", locs[0])
	}

	// Failed read retains bounded <= 1024 byte error snippet.
	longErr := "permission denied: " + strings.Repeat("详细错误信息", 200)
	tcFail := &acp.SessionUpdateToolCall{
		ToolCallId: "tc_read_fail",
		Kind:       acp.ToolKindRead,
		Name:       &name,
		Title:      "secret.env",
		Status:     acp.ToolCallStatusFailed,
		RawOutput:  json.RawMessage(fmt.Sprintf(`{"error":%q}`, longErr)),
	}
	failPayload := map[string]any{"toolCallId": "tc_read_fail"}
	enrichToolCallPayload(failPayload, tcFail, nil)
	out, ok := failPayload["output"].(string)
	if !ok || out == "" {
		t.Fatalf("failed read should retain error snippet, got %#v", failPayload["output"])
	}
	if len(out) > maxToolReadErrorBytes {
		t.Fatalf("failed read output len = %d > %d", len(out), maxToolReadErrorBytes)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("failed read output is not valid UTF-8")
	}
}

func TestEnrichToolCallPayloadDiffAndCommandNormalization(t *testing.T) {
	t.Parallel()

	t.Run("ACP Content Diff produces unified diff and stats", func(t *testing.T) {
		t.Parallel()
		name := "edit_file"
		oldText := "line1\nline2\nline3\nline4\n"
		newText := "line1\nline2-updated\nline3\nline4\nline5\n"
		tc := &acp.SessionUpdateToolCall{
			ToolCallId: "tc_diff_1",
			Kind:       acp.ToolKindEdit,
			Name:       &name,
			Title:      "src/app.ts",
			Status:     acp.ToolCallStatusCompleted,
			Content:    []acp.ToolCallContent{acp.ToolDiffContent("/repo/src/app.ts", newText, oldText)},
		}
		payload := map[string]any{}
		enrichToolCallPayload(payload, tc, nil)

		if payload["kind"] != "edit" {
			t.Fatalf("kind = %v", payload["kind"])
		}
		stats, ok := payload["diffStats"].(map[string]any)
		if !ok || stats["added"] != 2 || stats["removed"] != 1 {
			t.Fatalf("diffStats = %#v, want added=2 removed=1", payload["diffStats"])
		}
		diffStr, _ := payload["diff"].(string)
		if !strings.Contains(diffStr, "-line2") || !strings.Contains(diffStr, "+line2-updated") || !strings.Contains(diffStr, "+line5") {
			t.Fatalf("unexpected diff:\n%s", diffStr)
		}
		locs, ok := payload["locations"].([]map[string]any)
		if !ok || len(locs) != 1 || locs[0]["path"] != "/repo/src/app.ts" {
			t.Fatalf("locations = %#v", payload["locations"])
		}
	})

	t.Run("RawInput Edits and write_file synthesize bounded diffs", func(t *testing.T) {
		t.Parallel()
		editName := "edit_file"
		tc := &acp.SessionUpdateToolCall{
			ToolCallId: "tc_raw_edits",
			Kind:       acp.ToolKindEdit,
			Name:       &editName,
			Title:      "src/util.ts",
			Status:     acp.ToolCallStatusCompleted,
			RawInput: json.RawMessage(`{
				"Path": "/repo/src/util.ts",
				"Edits": [
					{"Target": "const a = 1;", "Replacement": "const a = 2;\nconst b = 3;"},
					{"Target": "return a;", "Replacement": "return a + b;"}
				]
			}`),
		}
		payload := map[string]any{}
		enrichToolCallPayload(payload, tc, nil)
		stats, _ := payload["diffStats"].(map[string]any)
		if stats["added"] != 3 || stats["removed"] != 2 {
			t.Fatalf("diffStats = %#v, want added=3 removed=2", stats)
		}
		if _, hasArgs := payload["args"]; hasArgs {
			t.Fatalf("bulky edit fields must be stripped from args, got %v", payload["args"])
		}

		writeName := "write_file"
		hugeNewFile := strings.Repeat("export const line = 'value';\n", 300)
		tcWrite := &acp.SessionUpdateToolCall{
			ToolCallId: "tc_write_big",
			Kind:       acp.ToolKindEdit,
			Name:       &writeName,
			Title:      "src/new.ts",
			Status:     acp.ToolCallStatusCompleted,
			RawInput:   json.RawMessage(fmt.Sprintf(`{"Path":"/repo/src/new.ts","Content":%q}`, hugeNewFile)),
		}
		wPayload := map[string]any{}
		enrichToolCallPayload(wPayload, tcWrite, nil)
		wStats, _ := wPayload["diffStats"].(map[string]any)
		if wStats["added"] != 300 || wStats["removed"] != 0 {
			t.Fatalf("write diffStats = %#v, want added=300 removed=0", wStats)
		}
		wDiff, _ := wPayload["diff"].(string)
		if len(wDiff) > maxToolDiffBytes {
			t.Fatalf("diff len = %d > %d", len(wDiff), maxToolDiffBytes)
		}
		if !strings.Contains(wDiff, "truncated") {
			t.Fatalf("expected truncation marker in oversized diff")
		}
	})

	t.Run("codex shell command array unwrapping, exitCode, and head+tail output bounding", func(t *testing.T) {
		t.Parallel()
		headPart := "HEADER_START\n" + strings.Repeat("middle stdout line\n", 500) + "FOOTER_END"
		tc := &acp.SessionUpdateToolCall{
			ToolCallId: "tc_exec_1",
			Kind:       acp.ToolKindExecute,
			Title:      "Run test suite",
			Status:     acp.ToolCallStatusCompleted,
			RawInput:   json.RawMessage(`{"cmd":["/bin/zsh","-lc","go test -race ./internal/runner/..."]}`),
			RawOutput:  json.RawMessage(fmt.Sprintf(`{"exit_code":1,"stdout":%q,"stderr":"FAIL pkg"}`, headPart)),
		}
		payload := map[string]any{}
		enrichToolCallPayload(payload, tc, nil)

		if payload["kind"] != "execute" {
			t.Fatalf("kind = %v", payload["kind"])
		}
		if payload["command"] != "go test -race ./internal/runner/..." {
			t.Fatalf("command = %q", payload["command"])
		}
		if payload["exitCode"] != 1 {
			t.Fatalf("exitCode = %#v, want 1", payload["exitCode"])
		}
		out, _ := payload["output"].(string)
		if len(out) > maxToolOutputBytes {
			t.Fatalf("output len = %d > %d", len(out), maxToolOutputBytes)
		}
		if !strings.Contains(out, "HEADER_START") || !strings.Contains(out, "FAIL pkg") || !strings.Contains(out, "bytes truncated") {
			t.Fatalf("expected head+tail preserved in output, got:\n%s", out)
		}
		if !utf8.ValidString(out) {
			t.Fatalf("output is not valid UTF-8")
		}
	})

	t.Run("claude Read offset+limit and locations capped at 8", func(t *testing.T) {
		t.Parallel()
		name := "Read"
		tc := &acp.SessionUpdateToolCall{
			ToolCallId: "tc_claude_read",
			Kind:       acp.ToolKindRead,
			Name:       &name,
			Title:      "Read",
			Status:     acp.ToolCallStatusCompleted,
			RawInput:   json.RawMessage(`{"file_path":"/repo/a.go","offset":20,"limit":30}`),
		}
		payload := map[string]any{}
		enrichToolCallPayload(payload, tc, nil)
		locs, _ := payload["locations"].([]map[string]any)
		if len(locs) != 1 || locs[0]["line"] != 20 || locs[0]["endLine"] != 49 {
			t.Fatalf("locations = %#v, want line=20 endLine=49", locs)
		}

		// Cap locations at 8.
		var manyLocs []acp.ToolCallLocation
		for i := 1; i <= 12; i++ {
			manyLocs = append(manyLocs, acp.ToolCallLocation{Path: fmt.Sprintf("/repo/f%d.go", i)})
		}
		tcMany := &acp.SessionUpdateToolCall{
			ToolCallId: "tc_many_locs",
			Kind:       acp.ToolKindSearch,
			Locations:  manyLocs,
		}
		pMany := map[string]any{}
		enrichToolCallPayload(pMany, tcMany, nil)
		gotMany, _ := pMany["locations"].([]map[string]any)
		if len(gotMany) != maxToolLocations {
			t.Fatalf("len(locations) = %d, want %d", len(gotMany), maxToolLocations)
		}
	})
}

func TestHandleSessionUpdateToolCallUpdatePartialAndReadSuppression(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	outbox, err := OpenLocalOutbox(ctx, filepath.Join(t.TempDir(), "outbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = outbox.Close() })

	r := &Runner{
		runCtx:       ctx,
		outbox:       outbox,
		coalescer:    NewChunkCoalescer(time.Minute, func(string, string, protocol.EventKind, string, ChunkMeta) {}),
		sessionOwner: map[acp.SessionId]string{},
		attempts:     map[string]*attemptContext{},
		drainingSIDs: map[acp.SessionId]bool{},
	}
	t.Cleanup(func() { r.coalescer.Close() })

	sid := acp.SessionId("sess_tool_detail")
	att := &attemptContext{
		dispatch: protocol.AttemptDispatchFrame{
			AttemptID:  "att_tool_detail",
			LeaseToken: "lease_tool_detail",
			Adapter:    protocol.AdapterCodex,
		},
		tracker: NewActiveSwarmTracker("att_tool_detail"),
	}
	r.sessionOwner[sid] = att.dispatch.AttemptID
	r.attempts[att.dispatch.AttemptID] = att

	// 1. Initial read ToolCall (in_progress)
	readName := "read_file"
	if err := r.handleSessionUpdate(ctx, acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			ToolCall: &acp.SessionUpdateToolCall{
				ToolCallId: "tc_r1",
				Kind:       acp.ToolKindRead,
				Name:       &readName,
				Title:      "README.md",
				Status:     acp.ToolCallStatusInProgress,
				RawInput:   json.RawMessage(`{"Path":"/repo/README.md","StartLine":1,"EndLine":20}`),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Follow-up ToolCallUpdate completing the read WITHOUT repeating Kind/Name, carrying full file text.
	if err := r.handleSessionUpdate(ctx, acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			ToolCallUpdate: &acp.SessionToolCallUpdate{
				ToolCallId: "tc_r1",
				Status:     acp.PatchSet(acp.ToolCallStatusCompleted),
				Content:    acp.PatchSet([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock("FULL SECRET FILE CONTENT"))}),
				RawOutput:  acp.PatchSet(json.RawMessage(`{"content":"FULL SECRET FILE CONTENT"}`)),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 3. ToolCallUpdate with partial invalid JSON RawInput while non-terminal -> must skip broken fragments.
	execName := "run_command"
	if err := r.handleSessionUpdate(ctx, acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			ToolCall: &acp.SessionUpdateToolCall{
				ToolCallId: "tc_e1",
				Kind:       acp.ToolKindExecute,
				Name:       &execName,
				Title:      "Run build",
				Status:     acp.ToolCallStatusPending,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.handleSessionUpdate(ctx, acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			ToolCallUpdate: &acp.SessionToolCallUpdate{
				ToolCallId: "tc_e1",
				Status:     acp.PatchSet(acp.ToolCallStatusInProgress),
				RawInput:   acp.PatchSet(json.RawMessage(`{"CommandLine":"go build`)), // partial invalid JSON
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// 4. Subsequent update with valid RawInput and completed output.
	if err := r.handleSessionUpdate(ctx, acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			ToolCallUpdate: &acp.SessionToolCallUpdate{
				ToolCallId: "tc_e1",
				Status:     acp.PatchSet(acp.ToolCallStatusCompleted),
				RawInput:   acp.PatchSet(json.RawMessage(`{"CommandLine":"go build ./..."}`)),
				RawOutput:  acp.PatchSet(json.RawMessage(`{"exit_code":0,"stdout":"build ok"}`)),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	_, frames, err := outbox.ReadUnacked(ctx, att.dispatch.AttemptID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 5 {
		t.Fatalf("expected 5 outbox frames, got %d", len(frames))
	}

	decodeEvPayload := func(outer map[string]any) map[string]any {
		t.Helper()
		p, _ := outer["payload"].(map[string]any)
		return p
	}

	// Frame 1: read completion update must NOT contain file content or output.
	pReadUpd := decodeEvPayload(frames[1].Payload)
	if _, hasOut := pReadUpd["output"]; hasOut {
		t.Fatalf("read ToolCallUpdate MUST NOT dump file output: %#v", pReadUpd)
	}
	rawFrame1, _ := json.Marshal(frames[1].Payload)
	if strings.Contains(string(rawFrame1), "FULL SECRET FILE CONTENT") {
		t.Fatalf("read ToolCallUpdate leaked file content into outbox payload")
	}

	// Frame 3: partial non-terminal update must NOT emit command or args from broken JSON.
	pPartial := decodeEvPayload(frames[3].Payload)
	if _, hasCmd := pPartial["command"]; hasCmd {
		t.Fatalf("partial invalid RawInput should not emit command: %#v", pPartial)
	}
	if _, hasArgs := pPartial["args"]; hasArgs {
		t.Fatalf("partial invalid RawInput should not emit args: %#v", pPartial)
	}

	// Frame 4: completed update emits command, exitCode=0, output="build ok".
	pDone := decodeEvPayload(frames[4].Payload)
	if pDone["command"] != "go build ./..." {
		t.Fatalf("completed command = %#v", pDone["command"])
	}
	if pDone["exitCode"] != float64(0) {
		t.Fatalf("completed exitCode = %#v, want 0", pDone["exitCode"])
	}
	if pDone["output"] != "build ok" {
		t.Fatalf("completed output = %#v, want build ok", pDone["output"])
	}
}

func TestHandleSessionUpdateCodexTerminalMetaAndMCPReadSuppression(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	outbox, err := OpenLocalOutbox(ctx, filepath.Join(t.TempDir(), "outbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = outbox.Close() })

	r := &Runner{
		runCtx:       ctx,
		outbox:       outbox,
		coalescer:    NewChunkCoalescer(time.Minute, func(string, string, protocol.EventKind, string, ChunkMeta) {}),
		sessionOwner: map[acp.SessionId]string{},
		attempts:     map[string]*attemptContext{},
		drainingSIDs: map[acp.SessionId]bool{},
	}
	t.Cleanup(func() { r.coalescer.Close() })

	sid := acp.SessionId("sess_codex_meta")
	att := &attemptContext{
		dispatch: protocol.AttemptDispatchFrame{
			AttemptID:  "att_codex_meta",
			LeaseToken: "lease_codex_meta",
			Adapter:    protocol.AdapterCodex,
		},
		tracker: NewActiveSwarmTracker("att_codex_meta"),
	}
	r.sessionOwner[sid] = att.dispatch.AttemptID
	r.attempts[att.dispatch.AttemptID] = att

	// 1. Codex command streaming output via _meta.terminal_output_delta and exit code via _meta.terminal_exit.
	if err := r.handleSessionUpdate(ctx, acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			ToolCall: &acp.SessionUpdateToolCall{
				ToolCallId: "tc_codex_cmd",
				Kind:       acp.ToolKindExecute,
				Title:      "Run tests",
				Status:     acp.ToolCallStatusInProgress,
				RawInput:   json.RawMessage(`{"cmd":["/bin/zsh","-lc","go test ./..."]}`),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.handleSessionUpdate(ctx, acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			ToolCallUpdate: &acp.SessionToolCallUpdate{
				ToolCallId: "tc_codex_cmd",
				Meta: acp.PatchSet(acp.Meta{
					"terminal_output_delta": json.RawMessage(`{"terminal_id":"tc_codex_cmd","data":"HEADER_LINE\n"}`),
				}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	bigMiddle := strings.Repeat("streamed terminal line\n", 400)
	if err := r.handleSessionUpdate(ctx, acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			ToolCallUpdate: &acp.SessionToolCallUpdate{
				ToolCallId: "tc_codex_cmd",
				Meta: acp.PatchSet(acp.Meta{
					"terminal_output_delta": json.RawMessage(fmt.Sprintf(`{"terminal_id":"tc_codex_cmd","data":%q}`, bigMiddle+"TAIL_LINE\n")),
				}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.handleSessionUpdate(ctx, acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			ToolCallUpdate: &acp.SessionToolCallUpdate{
				ToolCallId: "tc_codex_cmd",
				Status:     acp.PatchSet(acp.ToolCallStatusFailed),
				Meta: acp.PatchSet(acp.Meta{
					"terminal_exit": json.RawMessage(`{"terminal_id":"tc_codex_cmd","exit_code":2,"signal":null}`),
				}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Explicit ToolKindRead carrying _meta.is_mcp_tool_call=true MUST stay "read" and NEVER dump file body
	//    on either the initial frame or a follow-up Kind-less completion frame (including terminal_output_delta).
	mcpReadName := "mcp_fs_read_file"
	if err := r.handleSessionUpdate(ctx, acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			ToolCall: &acp.SessionUpdateToolCall{
				ToolCallId: "tc_mcp_read",
				Kind:       acp.ToolKindRead,
				Name:       &mcpReadName,
				Title:      "Read file 'src/secret.ts'",
				Status:     acp.ToolCallStatusInProgress,
				Meta:       acp.Meta{"is_mcp_tool_call": json.RawMessage(`true`)},
				Content:    []acp.ToolCallContent{acp.ToolContent(acp.TextBlock("SECRET_INITIAL_BODY"))},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.handleSessionUpdate(ctx, acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			ToolCallUpdate: &acp.SessionToolCallUpdate{
				ToolCallId: "tc_mcp_read",
				Status:     acp.PatchSet(acp.ToolCallStatusCompleted),
				Content:    acp.PatchSet([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock("SECRET_COMPLETED_BODY"))}),
				RawOutput:  acp.PatchSet(json.RawMessage(`{"content":"SECRET_COMPLETED_BODY"}`)),
				Meta: acp.PatchSet(acp.Meta{
					"terminal_output_delta": json.RawMessage(`{"data":"SECRET_DELTA_BODY"}`),
					"terminal_exit":         json.RawMessage(`{"exit_code":null}`),
				}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Orphan codex-acp read outputDelta / CommandReporter.completed(item, true) updates
	//    (arriving without an initial ToolCall frame, carrying only name="exec_command",
	//    rawOutput={"exit_code":0}, and _meta.terminal_output_delta.data="<file body>")
	//    MUST NOT misclassify as "execute" or dump file bodies into events.
	if err := r.handleSessionUpdate(ctx, acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			ToolCallUpdate: &acp.SessionToolCallUpdate{
				ToolCallId: "tc_orphan_read",
				Meta: acp.PatchSet(acp.Meta{
					"terminal_output_delta": json.RawMessage(`{"data":"SECRET_ORPHAN_DELTA"}`),
				}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.handleSessionUpdate(ctx, acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			ToolCallUpdate: &acp.SessionToolCallUpdate{
				ToolCallId: "tc_orphan_read",
				Name:       acp.PatchSet("exec_command"),
				Status:     acp.PatchSet(acp.ToolCallStatusCompleted),
				RawOutput:  acp.PatchSet(json.RawMessage(`{"exit_code":0}`)),
				Meta: acp.PatchSet(acp.Meta{
					"terminal_output_delta": json.RawMessage(`{"data":"SECRET_ORPHAN_COMPLETED"}`),
				}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	_, frames, err := outbox.ReadUnacked(ctx, att.dispatch.AttemptID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 8 {
		t.Fatalf("expected 8 outbox frames, got %d", len(frames))
	}
	evPayload := func(idx int) map[string]any {
		p, _ := frames[idx].Payload["payload"].(map[string]any)
		return p
	}

	// Delta #1 emitted initial chunk.
	if evPayload(1)["output"] != "HEADER_LINE\n" {
		t.Fatalf("delta #1 output = %#v", evPayload(1)["output"])
	}
	// Delta #2 merged delta #1 + #2 into bounded head+tail <= 6144 bytes.
	mergedOut, _ := evPayload(2)["output"].(string)
	if len(mergedOut) > maxToolOutputBytes || !utf8.ValidString(mergedOut) {
		t.Fatalf("merged delta output invalid or oversized: len=%d", len(mergedOut))
	}
	if !strings.Contains(mergedOut, "HEADER_LINE") || !strings.Contains(mergedOut, "TAIL_LINE") || !strings.Contains(mergedOut, "bytes truncated") {
		t.Fatalf("expected head+tail preserved in merged terminal delta, got:\n%s", mergedOut)
	}
	// Terminal exit frame emitted exitCode=2 from _meta.terminal_exit.
	if evPayload(3)["exitCode"] != float64(2) {
		t.Fatalf("terminal_exit exitCode = %#v, want 2", evPayload(3)["exitCode"])
	}

	// Explicit ToolKindRead + is_mcp_tool_call stayed "read" and leaked zero body on both frames.
	if evPayload(4)["kind"] != "read" {
		t.Fatalf("MCP-marked ToolKindRead initial kind = %#v, want read", evPayload(4)["kind"])
	}
	for _, idx := range []int{4, 5, 6, 7} {
		if _, hasOut := evPayload(idx)["output"]; hasOut {
			t.Fatalf("frame %d leaked read output: %#v", idx, evPayload(idx)["output"])
		}
		raw, _ := json.Marshal(frames[idx].Payload)
		if strings.Contains(string(raw), "SECRET_") {
			t.Fatalf("frame %d leaked secret file body", idx)
		}
	}
	if _, hasExit := evPayload(5)["exitCode"]; hasExit {
		t.Fatalf("null exit_code in terminal_exit must not emit exitCode: %#v", evPayload(5)["exitCode"])
	}
	if _, hasKind := evPayload(7)["kind"]; hasKind {
		t.Fatalf("orphan exec_command update without initial frame must not stamp kind: %#v", evPayload(7)["kind"])
	}
}
