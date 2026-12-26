package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func clearRunnerEnvVars(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"ORBIT_ATTEMPT_ID",
		"ORBIT_RUNNER_SOCK",
		"ORBIT_DELEGATE_TOKEN",
		"ORBIT_TASK_ID",
		"ORBIT_RUNNER_TOKEN",
		"ORBIT_ACTOR_KIND",
	} {
		t.Setenv(k, "")
	}
}

func TestCLIDeliveriesShowAndDiff(t *testing.T) {
	clearRunnerEnvVars(t)
	ctx := context.Background()

	var lastDiffFileQuery string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/deliveries/dlv_abc123", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.DeliveryDetailResponse{
			Delivery: protocol.DeliveryView{
				DeliveryID: "dlv_abc123",
				ProjectID:  "hebi8-orbit",
				TaskID:     "tsk_1",
				AttemptID:  "att_1",
				BaseSHA:    "11111112222222",
				HeadSHA:    "aaaaaaa3333333",
				Summary:    "Implement P0-P3 MCP fixes",
				Manifest: protocol.DeliveryManifest{
					FilesChanged: 2,
					Insertions:   14,
					Deletions:    3,
				},
			},
			ReviewState: protocol.InboxOpen,
			DiffFiles: []protocol.DiffFileStat{
				{Path: "internal/mcpserver/server.go", Status: "M", Insertions: 12, Deletions: 3},
				{Path: "cmd/h8o/deliveries.go", Status: "A", Insertions: 2, Deletions: 0},
			},
		})
	})
	mux.HandleFunc("GET /api/deliveries/dlv_abc123/diff", func(w http.ResponseWriter, r *http.Request) {
		lastDiffFileQuery = r.URL.Query().Get("file")
		// Mirror real Hub ComputeMirrorDiff: Files always lists all changed files in the delivery,
		// while DiffText is filtered to the requested file (empty when no file matches).
		files := []protocol.DiffFileStat{
			{Path: "internal/mcpserver/server.go", Status: "modified", Insertions: 12, Deletions: 3},
			{Path: "cmd/h8o/deliveries.go", Status: "added", Insertions: 2, Deletions: 0},
			{Path: "internal/new.go", OldPath: "internal/old.go", Status: "renamed", Insertions: 1, Deletions: 1},
		}
		diffText := "diff --git a/internal/mcpserver/server.go b/internal/mcpserver/server.go\n+hello"
		if lastDiffFileQuery != "" {
			clean := filepath.ToSlash(filepath.Clean(lastDiffFileQuery))
			diffText = ""
			for _, f := range files {
				if f.Path == clean || (f.OldPath != "" && f.OldPath == clean) {
					diffText = "diff --git a/" + f.Path + " b/" + f.Path + "\n+filtered"
					break
				}
			}
		}
		_ = json.NewEncoder(w).Encode(protocol.DeliveryDiffResponse{
			DeliveryID: "dlv_abc123",
			BaseSHA:    "11111112222222",
			HeadSHA:    "aaaaaaa3333333",
			File:       lastDiffFileQuery,
			Files:      files,
			DiffText:   diffText,
		})
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	runCmd := func(args ...string) string {
		t.Helper()
		var out, errBuf bytes.Buffer
		if err := run(ctx, args, &out, &errBuf); err != nil {
			t.Fatalf("h8o %v failed: %v (stderr=%s)", args, err, errBuf.String())
		}
		return out.String()
	}

	// 1. deliveries show
	showOut := runCmd("deliveries", "show", "dlv_abc123", "--hub", ts.URL)
	for _, want := range []string{
		"Delivery dlv_abc123 project=hebi8-orbit task=tsk_1 attempt=att_1",
		"1111111..aaaaaaa",
		"review=open",
		"Implement P0-P3 MCP fixes",
		"+12/-3",
		"internal/mcpserver/server.go",
		"cmd/h8o/deliveries.go",
	} {
		if !strings.Contains(showOut, want) {
			t.Fatalf("deliveries show output missing %q:\n%s", want, showOut)
		}
	}

	// 2. shorthand `h8o dlv <deliveryId> --json`
	showJSON := runCmd("dlv", "dlv_abc123", "--hub", ts.URL, "--json")
	var detail protocol.DeliveryDetailResponse
	if err := json.Unmarshal([]byte(showJSON), &detail); err != nil || detail.Delivery.DeliveryID != "dlv_abc123" {
		t.Fatalf("unexpected deliveries show --json output: err=%v out=%s", err, showJSON)
	}

	// 3. deliveries diff (default text ensures trailing newline)
	diffOut := runCmd("deliveries", "diff", "dlv_abc123", "--hub", ts.URL)
	if !strings.HasSuffix(diffOut, "\n") || !strings.Contains(diffOut, "+hello") {
		t.Fatalf("unexpected deliveries diff output: %q", diffOut)
	}

	// 4. deliveries diff --file <path>
	diffFileOut := runCmd("deliveries", "diff", "dlv_abc123", "--file", "internal/mcpserver/server.go", "--hub", ts.URL)
	if lastDiffFileQuery != "internal/mcpserver/server.go" {
		t.Fatalf("expected file query internal/mcpserver/server.go, got %q", lastDiffFileQuery)
	}
	if !strings.Contains(diffFileOut, "+filtered") || !strings.HasSuffix(diffFileOut, "\n") {
		t.Fatalf("unexpected deliveries diff --file output: %q", diffFileOut)
	}

	// 5. deliveries diff --stat (unfiltered: all delivery files)
	statOut := runCmd("deliveries", "diff", "dlv_abc123", "--stat", "--hub", ts.URL)
	if !strings.Contains(statOut, "3 files, +15/-4") || !strings.Contains(statOut, "cmd/h8o/deliveries.go") {
		t.Fatalf("unexpected deliveries diff --stat output:\n%s", statOut)
	}

	// 5b. deliveries diff --file <path> --stat filters full Hub Files list to the matching file
	statFileOut := runCmd("deliveries", "diff", "dlv_abc123", "--file", "./internal/mcpserver/server.go", "--stat", "--hub", ts.URL)
	if !strings.Contains(statFileOut, "1 files, +12/-3") ||
		!strings.Contains(statFileOut, "internal/mcpserver/server.go") ||
		strings.Contains(statFileOut, "cmd/h8o/deliveries.go") {
		t.Fatalf("deliveries diff --file --stat failed to filter files:\n%s", statFileOut)
	}

	// 5c. deliveries diff --file <oldPath> --stat matches renamed file by OldPath
	statRenameOut := runCmd("deliveries", "diff", "dlv_abc123", "--file", "internal/old.go", "--stat", "--hub", ts.URL)
	if !strings.Contains(statRenameOut, "1 files, +1/-1") || !strings.Contains(statRenameOut, "internal/old.go -> internal/new.go") {
		t.Fatalf("deliveries diff --file <oldPath> --stat failed to match rename:\n%s", statRenameOut)
	}

	// 5d. deliveries diff --file <non-matching> --stat reports 0 files, +0/-0
	statMissOut := runCmd("deliveries", "diff", "dlv_abc123", "--file", "no-match.go", "--stat", "--hub", ts.URL)
	if !strings.Contains(statMissOut, "0 files, +0/-0") || !strings.Contains(statMissOut, "(no changed files)") {
		t.Fatalf("deliveries diff --file no-match --stat should report 0 files:\n%s", statMissOut)
	}

	// 6. deliveries diff --json
	diffJSON := runCmd("deliveries", "diff", "dlv_abc123", "--json", "--hub", ts.URL)
	var diffResp protocol.DeliveryDiffResponse
	if err := json.Unmarshal([]byte(diffJSON), &diffResp); err != nil || diffResp.DeliveryID != "dlv_abc123" {
		t.Fatalf("unexpected deliveries diff --json output: err=%v out=%s", err, diffJSON)
	}
}

func TestHubClient_AutomaticRunnerAgentActorHeaders(t *testing.T) {
	ctx := context.Background()

	var gotActorKind, gotAttemptID string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotActorKind = r.Header.Get("X-Orbit-Actor-Kind")
		gotAttemptID = r.Header.Get("X-Orbit-Attempt-Id")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()

	c := &hubClient{baseURL: ts.URL, http: ts.Client()}

	// 1. Clean human shell (all runner env vars cleared) -> headers omitted
	clearRunnerEnvVars(t)
	if _, err := c.doJSON(ctx, http.MethodGet, "/api/health", nil); err != nil {
		t.Fatalf("clean shell doJSON: %v", err)
	}
	if gotActorKind != "" || gotAttemptID != "" {
		t.Fatalf("expected empty actor headers outside runner env, got actor=%q attempt=%q", gotActorKind, gotAttemptID)
	}

	// 2. Agent Shell with ORBIT_RUNNER_SOCK only -> automatic X-Orbit-Actor-Kind: agent
	clearRunnerEnvVars(t)
	t.Setenv("ORBIT_RUNNER_SOCK", "/tmp/orbit-runner-test.sock")
	if _, err := c.doJSON(ctx, http.MethodGet, "/api/health", nil); err != nil {
		t.Fatalf("runner sock doJSON: %v", err)
	}
	if gotActorKind != string(protocol.ActorAgent) || gotAttemptID != "" {
		t.Fatalf("expected X-Orbit-Actor-Kind=agent when ORBIT_RUNNER_SOCK set, got actor=%q attempt=%q", gotActorKind, gotAttemptID)
	}

	// 3. Agent Shell with ORBIT_RUNNER_SOCK + ORBIT_ATTEMPT_ID -> both headers sent
	clearRunnerEnvVars(t)
	t.Setenv("ORBIT_RUNNER_SOCK", "/tmp/orbit-runner-test.sock")
	t.Setenv("ORBIT_ATTEMPT_ID", "att_shell_42")
	if _, err := c.doJSON(ctx, http.MethodGet, "/api/health", nil); err != nil {
		t.Fatalf("runner sock+attempt doJSON: %v", err)
	}
	if gotActorKind != string(protocol.ActorAgent) || gotAttemptID != "att_shell_42" {
		t.Fatalf("expected actor=agent attempt=att_shell_42, got actor=%q attempt=%q", gotActorKind, gotAttemptID)
	}

	// 4. Explicit extraHeaders override automatic runner headers
	if _, err := c.doJSONWithHeaders(ctx, http.MethodGet, "/api/health", nil, map[string]string{
		"X-Orbit-Actor-Kind": "pa",
	}); err != nil {
		t.Fatalf("explicit override doJSONWithHeaders: %v", err)
	}
	if gotActorKind != "pa" || gotAttemptID != "att_shell_42" {
		t.Fatalf("expected explicit extraHeader to override actor kind to pa, got actor=%q attempt=%q", gotActorKind, gotAttemptID)
	}
}

func TestCLIMCPServe_ProfileFlagAndEnv(t *testing.T) {
	ctx := context.Background()

	listTools := func(args []string) []string {
		t.Helper()
		var out, errBuf bytes.Buffer
		in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n")
		if err := runMCPServe(ctx, args, in, &out, &errBuf); err != nil {
			t.Fatalf("runMCPServe(%v) failed: %v (stderr=%s)", args, err, errBuf.String())
		}
		var resp struct {
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
			t.Fatalf("decode tools/list: %v (%s)", err, out.String())
		}
		names := make([]string, 0, len(resp.Result.Tools))
		for _, tool := range resp.Result.Tools {
			names = append(names, tool.Name)
		}
		return names
	}

	t.Setenv("ORBIT_MCP_PROFILE", "reviewer")
	if got := listTools(nil); len(got) != 6 {
		t.Fatalf("ORBIT_MCP_PROFILE=reviewer: got %d tools (%v), want 6", len(got), got)
	}
	if got := listTools([]string{"--profile", "pa"}); len(got) != 10 {
		t.Fatalf("--profile pa override: got %d tools (%v), want 10", len(got), got)
	}
}
