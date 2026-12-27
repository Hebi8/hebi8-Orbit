package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
	"github.com/Hebi8/hebi8-Orbit/internal/testutil"
)

func TestCLIContextDecide_RunnerAgentAuthorityAndUnifiedRawQuoteCoords(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	repoPath := filepath.Join(tmp, "repo")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(dataDir, 0o755)
	_ = os.MkdirAll(repoPath, 0o755)

	machinesYAML := `schemaVersion: 1
machines:
  hub-node:
    displayName: "hub-node"
    transport: local_ws
    capabilities: [primary-dev]
`
	projectsYAML := `schemaVersion: 1
projects:
  demo-app:
    displayName: "Demo App"
    repoIdentity: "github.com/example-org/demo-app"
    defaultBranch: "main"
    defaultCapability: "primary-dev"
    defaultAdapter: "agy"
    anchors:
      primary-dev:
        machine: "hub-node"
        repoPath: "` + filepath.ToSlash(repoPath) + `"
`
	_ = os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(machinesYAML), 0o644)
	_ = os.WriteFile(filepath.Join(cfgDir, "projects.yaml"), []byte(projectsYAML), 0o644)

	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hubCfg := protocol.DefaultHubConfig()
	hubCfg.ConfigDir = cfgDir
	hubCfg.DataDir = dataDir
	hubCfg.DevOpen = true

	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:      hubCfg,
		Store:          st,
		DisableAutoBus: true,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(srv.Shutdown)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	mixed := "[System Delta]\n<network_delta>sync</network_delta>\n保留侧栏入口。"
	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:       "demo-app",
		Title:           "CLI Continuity Test",
		Goal:            mixed,
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorHuman,
		ActorID:         "human",
		InputProvenance: protocol.InputProvenanceHumanDirect,
		CreateAttempt:   true,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.TaskID
	inputs, err := st.ListTaskContextInputs(ctx, taskID, 5)
	if err != nil || len(inputs) != 1 {
		t.Fatalf("ListTaskContextInputs: len=%d err=%v", len(inputs), err)
	}
	var humanPt *protocol.ContextInputPart
	for i := range inputs[0].Parts {
		if inputs[0].Parts[i].Trusted && inputs[0].Parts[i].Kind == protocol.InputPartHuman {
			humanPt = &inputs[0].Parts[i]
			break
		}
	}
	if humanPt == nil || humanPt.StartByte == 0 {
		t.Fatalf("expected non-zero-offset CJK human part, got %+v", inputs[0].Parts)
	}

	// 1. Inside Runner-spawned execution (ORBIT_ATTEMPT_ID set, NO quote):
	//    MUST enforce agent caller semantics and record candidate_unverified (NEVER confirmed_human)!
	t.Setenv("ORBIT_RUNNER_SOCK", "")
	t.Setenv("ORBIT_DELEGATE_TOKEN", "")
	t.Setenv("ORBIT_TASK_ID", "")
	t.Setenv("ORBIT_ATTEMPT_ID", created.Attempt.AttemptID)
	var out, errOut bytes.Buffer
	if err := runContext(ctx, []string{
		"decide", taskID,
		"--hub", ts.URL,
		"--rule", "agent-unquoted",
		"--change", "restrict",
		"--summary", "Unquoted agent claim",
		"--json",
	}, &out, &errOut); err != nil {
		t.Fatalf("context decide (runner env unquoted): %v (stderr=%s)", err, errOut.String())
	}
	var decUnquoted protocol.ContextDecision
	if err := json.Unmarshal(out.Bytes(), &decUnquoted); err != nil {
		t.Fatalf("decode decUnquoted: %v (%s)", err, out.String())
	}
	if decUnquoted.Authority != protocol.AuthorityCandidateUnverified {
		t.Fatalf("runner CLI without quote MUST downgrade to candidate_unverified, got %s", decUnquoted.Authority)
	}

	// 2. Inside Runner-spawned execution WITH exact CLI-displayed raw UTF-8 offsets [StartByte:EndByte] + --part + valid SHA-256:
	//    MUST succeed with confirmed_human and canonical raw RangeBytes (R1 #9)!
	out.Reset()
	errOut.Reset()
	sum := sha256.Sum256([]byte(humanPt.Text))
	rawRange := strconv.Itoa(humanPt.StartByte) + ":" + strconv.Itoa(humanPt.EndByte)
	if err := runContext(ctx, []string{
		"decide", taskID,
		"--hub", ts.URL,
		"--rule", "sidebar-entry",
		"--change", "preserve",
		"--artifact", "nav",
		"--summary", "Keep sidebar entry",
		"--input", inputs[0].InputID,
		"--part", humanPt.PartID,
		"--range", rawRange,
		"--sha256", hex.EncodeToString(sum[:]),
		"--json",
	}, &out, &errOut); err != nil {
		t.Fatalf("context decide (runner env with raw range + --part): %v (stderr=%s)", err, errOut.String())
	}
	var decQuoted protocol.ContextDecision
	if err := json.Unmarshal(out.Bytes(), &decQuoted); err != nil {
		t.Fatalf("decode decQuoted: %v", err)
	}
	if decQuoted.Authority != protocol.AuthorityConfirmedHuman {
		t.Fatalf("expected confirmed_human with verified raw byte quote + --part, got %s", decQuoted.Authority)
	}
	if decQuoted.Quote == nil || len(decQuoted.Quote.RangeBytes) != 2 ||
		decQuoted.Quote.RangeBytes[0] != humanPt.StartByte || decQuoted.Quote.RangeBytes[1] != humanPt.EndByte {
		t.Fatalf("expected canonical raw byte range [%d,%d), got %+v", humanPt.StartByte, humanPt.EndByte, decQuoted.Quote)
	}

	// 3. Inside Runner session with ORBIT_RUNNER_SOCK + ORBIT_DELEGATE_TOKEN -> MUST route via /delegate/context-decision!
	sockPath := filepath.Join(testutil.TempDir(t), "d.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	}()
	delegateCalled := false
	sockMux := http.NewServeMux()
	sockMux.HandleFunc("/delegate/context-decision", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Orbit-Delegate-Token") != "tok_ctx_1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		delegateCalled = true
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(protocol.ContextDecision{
			ID:        "dec_via_sock",
			TaskID:    taskID,
			RuleID:    "via-sock",
			Change:    protocol.DecisionRestrict,
			Authority: protocol.AuthorityCandidateUnverified,
		})
	})
	sockSrv := &http.Server{Handler: sockMux}
	go func() { _ = sockSrv.Serve(ln) }()
	defer func() { _ = sockSrv.Close() }()

	t.Setenv("ORBIT_RUNNER_SOCK", sockPath)
	t.Setenv("ORBIT_DELEGATE_TOKEN", "tok_ctx_1")
	t.Setenv("ORBIT_TASK_ID", taskID)
	out.Reset()
	errOut.Reset()
	if err := runContext(ctx, []string{
		"decide", taskID,
		"--rule", "via-sock",
		"--change", "restrict",
		"--summary", "Socket delegated decision",
	}, &out, &errOut); err != nil {
		t.Fatalf("context decide via delegate socket: %v", err)
	}
	if !delegateCalled || !strings.Contains(out.String(), "dec_via_sock") {
		t.Fatalf("expected /delegate/context-decision routing, called=%v out=%q", delegateCalled, out.String())
	}

	// 4. Direct human operator CLI (no runner env vars) -> records confirmed_human directly.
	t.Setenv("ORBIT_RUNNER_SOCK", "")
	t.Setenv("ORBIT_DELEGATE_TOKEN", "")
	t.Setenv("ORBIT_TASK_ID", "")
	t.Setenv("ORBIT_ATTEMPT_ID", "")
	out.Reset()
	errOut.Reset()
	if err := runContext(ctx, []string{
		"decide", taskID,
		"--hub", ts.URL,
		"--rule", "human-direct-cli",
		"--change", "preserve",
		"--summary", "Direct human operator rule",
		"--json",
	}, &out, &errOut); err != nil {
		t.Fatalf("context decide (human operator): %v (stderr=%s)", err, errOut.String())
	}
	var decHuman protocol.ContextDecision
	if err := json.Unmarshal(out.Bytes(), &decHuman); err != nil {
		t.Fatalf("decode decHuman: %v", err)
	}
	if decHuman.Authority != protocol.AuthorityConfirmedHuman {
		t.Fatalf("expected direct human CLI to record confirmed_human, got %s", decHuman.Authority)
	}

	// 5. GoalTrail CLI: human operator can pivot/query goals; runner agent can read goals but gets 403 on mutation.
	out.Reset()
	errOut.Reset()
	if err := runContext(ctx, []string{
		"goal", taskID, "--hub", ts.URL, "--action", "pivot", "--title", "Pivoted continuity goal", "--json",
	}, &out, &errOut); err != nil {
		t.Fatalf("context goal pivot (human): %v (stderr=%s)", err, errOut.String())
	}
	var gv protocol.GoalTrailView
	if err := json.Unmarshal(out.Bytes(), &gv); err != nil || len(gv.GoalTrail) != 2 || gv.ActiveGoalID == "" {
		t.Fatalf("unexpected GoalTrailView after pivot: %+v err=%v", gv, err)
	}

	t.Setenv("ORBIT_ATTEMPT_ID", created.Attempt.AttemptID)
	out.Reset()
	errOut.Reset()
	if err := runContext(ctx, []string{"goals", taskID, "--hub", ts.URL}, &out, &errOut); err != nil || !strings.Contains(out.String(), "Pivoted continuity goal") {
		t.Fatalf("runner read-only context goals failed: err=%v out=%s", err, out.String())
	}
	out.Reset()
	errOut.Reset()
	if err := runContext(ctx, []string{"goal", taskID, "--hub", ts.URL, "--action", "start", "--title", "Agent goal"}, &out, &errOut); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected 403 for runner agent context goal mutation, got err=%v", err)
	}

	// 6. Worktree CWD auto-addressing via /delegate/whoami when ORBIT_TASK_ID and positional <taskId> are omitted.
	whoamiMatched := true
	var gotWhoamiCWD string
	whoamiSockPath := filepath.Join(testutil.TempDir(t), "whoami.sock")
	whoamiLn, err := net.Listen("unix", whoamiSockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = whoamiLn.Close()
		_ = os.Remove(whoamiSockPath)
	}()
	whoamiMux := http.NewServeMux()
	whoamiMux.HandleFunc("/delegate/whoami", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotWhoamiCWD = body["cwd"]
		if !whoamiMatched {
			_ = json.NewEncoder(w).Encode(map[string]any{"matched": false})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"matched":    true,
			"task_id":    taskID,
			"attempt_id": created.Attempt.AttemptID,
			"project_id": "demo-app",
		})
	})
	whoamiSrv := &http.Server{Handler: whoamiMux}
	go func() { _ = whoamiSrv.Serve(whoamiLn) }()
	defer func() { _ = whoamiSrv.Close() }()

	t.Setenv("ORBIT_RUNNER_SOCK", whoamiSockPath)
	t.Setenv("ORBIT_DELEGATE_TOKEN", "")
	t.Setenv("ORBIT_TASK_ID", "")
	t.Setenv("ORBIT_ATTEMPT_ID", "")

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"decisions", []string{"decisions", "--hub", ts.URL}, taskID},
		{"goals", []string{"goals", "--hub", ts.URL}, "Pivoted continuity goal"},
		{"inputs", []string{"inputs", "--hub", ts.URL}, inputs[0].InputID},
		{"view", []string{"view", "--hub", ts.URL}, taskID},
		{"decide", []string{"decide", "--hub", ts.URL, "--rule", "auto-cwd", "--change", "restrict", "--summary", "Resolved from whoami", "--json"}, `"ruleId"`},
	} {
		out.Reset()
		errOut.Reset()
		if err := runContext(ctx, tc.args, &out, &errOut); err != nil {
			t.Fatalf("context %s via /delegate/whoami failed: %v (stderr=%s)", tc.name, err, errOut.String())
		}
		if !strings.Contains(out.String(), tc.want) {
			t.Fatalf("context %s output missing %q: %s", tc.name, tc.want, out.String())
		}
		if gotWhoamiCWD == "" {
			t.Fatalf("context %s did not send cwd to /delegate/whoami", tc.name)
		}
	}

	// 7. ORBIT_TASK_ID fallback without socket resolves taskId cleanly.
	t.Setenv("ORBIT_RUNNER_SOCK", "")
	t.Setenv("ORBIT_TASK_ID", taskID)
	out.Reset()
	errOut.Reset()
	if err := runContext(ctx, []string{"decisions", "--hub", ts.URL}, &out, &errOut); err != nil || !strings.Contains(out.String(), taskID) {
		t.Fatalf("context decisions via ORBIT_TASK_ID failed: err=%v out=%s", err, out.String())
	}

	// 8. Outside an active attempt (unmatched whoami or absent socket) with no positional arg returns clear usage error.
	t.Setenv("ORBIT_TASK_ID", "")
	whoamiMatched = false
	for _, sock := range []string{"", whoamiSockPath} {
		t.Setenv("ORBIT_RUNNER_SOCK", sock)
		for _, sub := range []string{"decisions", "goals", "inputs", "view", "decide"} {
			out.Reset()
			errOut.Reset()
			err := runContext(ctx, []string{sub, "--hub", ts.URL}, &out, &errOut)
			if err == nil || !strings.Contains(err.Error(), "usage: h8o context "+sub) {
				t.Fatalf("expected clear usage error for %s (sock=%q), got err=%v", sub, sock, err)
			}
		}
	}
}
