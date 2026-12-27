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
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
	"github.com/Hebi8/hebi8-Orbit/internal/testutil"
)

func TestCLIContextGoalDelegateAndWhoami(t *testing.T) {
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
	childCreated, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:       "demo-app",
		ParentTaskID:    taskID,
		Title:           "Child Task",
		Goal:            "Child goal",
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorAgent,
		ActorID:         "agent",
		InputProvenance: protocol.InputProvenanceAgentDelegation,
		CreateAttempt:   true,
	})
	if err != nil {
		t.Fatalf("CreateTask child: %v", err)
	}
	inputs, err := st.ListTaskContextInputs(ctx, taskID, 5)
	if err != nil || len(inputs) != 1 {
		t.Fatalf("ListTaskContextInputs: len=%d err=%v", len(inputs), err)
	}

	// 1. Retired subcommands must return unknown subcommand error.
	var out, errOut bytes.Buffer
	for _, retired := range []string{"decisions", "decide", "view"} {
		out.Reset()
		errOut.Reset()
		if err := runContext(ctx, []string{retired, taskID, "--hub", ts.URL}, &out, &errOut); err == nil {
			t.Fatalf("expected retired subcommand %q to fail", retired)
		}
	}

	// 2. Direct human operator CLI can pivot, propose, and dismiss_proposal.
	t.Setenv("ORBIT_RUNNER_SOCK", "")
	t.Setenv("ORBIT_DELEGATE_TOKEN", "")
	t.Setenv("ORBIT_TASK_ID", "")
	t.Setenv("ORBIT_ATTEMPT_ID", "")
	out.Reset()
	errOut.Reset()
	if err := runContext(ctx, []string{
		"goal", taskID, "--hub", ts.URL, "--action", "pivot", "--title", "聚焦目标链简化", "--json",
	}, &out, &errOut); err != nil {
		t.Fatalf("context goal pivot (human): %v (stderr=%s)", err, errOut.String())
	}
	var gv protocol.GoalTrailView
	if err := json.Unmarshal(out.Bytes(), &gv); err != nil || len(gv.GoalTrail) != 2 || gv.ActiveGoalID == "" {
		t.Fatalf("unexpected GoalTrailView after pivot: %+v err=%v", gv, err)
	}

	// 3. Top-level Runner agent (ORBIT_ATTEMPT_ID set) can propose and directly update GoalTrail,
	// while child task mutation returns 403.
	t.Setenv("ORBIT_ATTEMPT_ID", created.Attempt.AttemptID)
	out.Reset()
	errOut.Reset()
	if err := runContext(ctx, []string{
		"goal", taskID, "--hub", ts.URL, "--action", "pivot", "--title", "建议转向检查冷恢复", "--propose", "--json",
	}, &out, &errOut); err != nil {
		t.Fatalf("context goal --propose (agent): %v (stderr=%s)", err, errOut.String())
	}
	var gProp protocol.GoalTrailView
	if err := json.Unmarshal(out.Bytes(), &gProp); err != nil || gProp.PendingProposal == nil ||
		gProp.PendingProposal.ProposedBy != protocol.ActorAgent || gProp.PendingProposal.Title != "建议转向检查冷恢复" {
		t.Fatalf("unexpected agent PendingProposal: %+v err=%v", gProp, err)
	}

	// Text output of `h8o context goals` includes the pending proposal summary.
	out.Reset()
	errOut.Reset()
	if err := runContext(ctx, []string{"goals", taskID, "--hub", ts.URL}, &out, &errOut); err != nil ||
		!strings.Contains(out.String(), "聚焦目标链简化") || !strings.Contains(out.String(), "建议转向检查冷恢复") {
		t.Fatalf("context goals text output missing goal or proposal: err=%v out=%s", err, out.String())
	}

	// Child task remains forbidden (403), and child's active attemptId targeting parent task is also forbidden (403).
	out.Reset()
	errOut.Reset()
	if err := runContext(ctx, []string{
		"goal", childCreated.Task.TaskID, "--hub", ts.URL, "--action", "start", "--title", "禁止子会话改目标",
	}, &out, &errOut); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected 403 for child task context goal mutation, got err=%v", err)
	}
	t.Setenv("ORBIT_ATTEMPT_ID", childCreated.Attempt.AttemptID)
	out.Reset()
	errOut.Reset()
	if err := runContext(ctx, []string{
		"goal", taskID, "--hub", ts.URL, "--action", "start", "--title", "禁止子会话越权改父目标",
	}, &out, &errOut); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected 403 when child attemptId targets parent task via direct HTTP, got err=%v", err)
	}
	t.Setenv("ORBIT_ATTEMPT_ID", created.Attempt.AttemptID)

	// 4. Inside Runner session with ORBIT_RUNNER_SOCK (both with ORBIT_DELEGATE_TOKEN and real
	// tokenless agent shell) -> MUST route via /delegate/context-goal and never fall back to direct HTTP!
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
	requireToken := true
	var gotDelegateBody map[string]any
	sockMux := http.NewServeMux()
	sockMux.HandleFunc("/delegate/context-goal", func(w http.ResponseWriter, r *http.Request) {
		if requireToken && r.Header.Get("X-Orbit-Delegate-Token") != "tok_goal_1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		delegateCalled = true
		gotDelegateBody = nil
		_ = json.NewDecoder(r.Body).Decode(&gotDelegateBody)
		if tid, _ := gotDelegateBody["taskId"].(string); tid != "" && tid != taskID {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "cannot modify goal trail of another task"})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(protocol.GoalTrailView{
			ActiveGoalID: "goal_via_sock",
			GoalTrail: []protocol.GoalEntry{{
				ID:    "goal_via_sock",
				Title: "经由套接字更新目标",
				State: protocol.GoalStateActive,
			}},
		})
	})
	sockSrv := &http.Server{Handler: sockMux}
	go func() { _ = sockSrv.Serve(ln) }()
	defer func() { _ = sockSrv.Close() }()

	t.Setenv("ORBIT_RUNNER_SOCK", sockPath)
	t.Setenv("ORBIT_DELEGATE_TOKEN", "tok_goal_1")
	t.Setenv("ORBIT_TASK_ID", taskID)
	out.Reset()
	errOut.Reset()
	if err := runContext(ctx, []string{
		"goal", "--action", "pivot", "--title", "经由套接字更新目标", "--propose",
	}, &out, &errOut); err != nil {
		t.Fatalf("context goal via delegate socket: %v (stderr=%s)", err, errOut.String())
	}
	if !delegateCalled || !strings.Contains(out.String(), "经由套接字更新目标") {
		t.Fatalf("expected /delegate/context-goal routing, called=%v out=%q", delegateCalled, out.String())
	}
	if gotDelegateBody["action"] != "pivot" || gotDelegateBody["propose"] != true {
		t.Fatalf("expected action=pivot & propose=true in delegate payload, got %+v", gotDelegateBody)
	}

	// 4b. Real agent shell (ORBIT_RUNNER_SOCK only, no ORBIT_DELEGATE_TOKEN): sends cwd over
	// /delegate/context-goal and forwards positional cross-task target for 403 rejection.
	requireToken = false
	delegateCalled = false
	t.Setenv("ORBIT_DELEGATE_TOKEN", "")
	t.Setenv("ORBIT_TASK_ID", "")
	t.Setenv("ORBIT_ATTEMPT_ID", "")
	out.Reset()
	errOut.Reset()
	if err := runContext(ctx, []string{
		"goal", "--action", "start", "--title", "无令牌壳内更新目标", "--json",
	}, &out, &errOut); err != nil {
		t.Fatalf("tokenless agent shell context goal failed: %v (stderr=%s)", err, errOut.String())
	}
	if cwdVal, _ := gotDelegateBody["cwd"].(string); !delegateCalled || strings.TrimSpace(cwdVal) == "" {
		t.Fatalf("expected tokenless /delegate/context-goal with cwd, called=%v body=%+v", delegateCalled, gotDelegateBody)
	}
	delegateCalled = false
	out.Reset()
	errOut.Reset()
	if err := runContext(ctx, []string{
		"goal", childCreated.Task.TaskID, "--action", "start", "--title", "跨任务禁止回退HTTP",
	}, &out, &errOut); err == nil || !delegateCalled || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected cross-task positional arg to stay on socket and fail 403, called=%v err=%v", delegateCalled, err)
	}

	// 5. Worktree CWD auto-addressing via /delegate/whoami when ORBIT_TASK_ID and positional <taskId> are omitted.
	whoamiMatched, gotWhoamiCWD := true, ""
	whoamiSockPath := filepath.Join(testutil.TempDir(t), "whoami.sock")
	whoamiLn, err := net.Listen("unix", whoamiSockPath)
	if err != nil {
		t.Fatal(err)
	}
	whoamiSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotWhoamiCWD = body["cwd"]
		resp := map[string]any{"matched": whoamiMatched, "task_id": taskID, "attempt_id": created.Attempt.AttemptID, "project_id": "demo-app"}
		if !whoamiMatched {
			resp = map[string]any{"matched": false}
		}
		_ = json.NewEncoder(w).Encode(resp)
	})}
	go func() { _ = whoamiSrv.Serve(whoamiLn) }()
	t.Cleanup(func() { _ = whoamiSrv.Close(); _ = whoamiLn.Close(); _ = os.Remove(whoamiSockPath) })

	t.Setenv("ORBIT_RUNNER_SOCK", whoamiSockPath)
	t.Setenv("ORBIT_DELEGATE_TOKEN", "")
	t.Setenv("ORBIT_TASK_ID", "")
	t.Setenv("ORBIT_ATTEMPT_ID", "")

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"goals", []string{"goals", "--hub", ts.URL}, "聚焦目标链简化"},
		{"inputs", []string{"inputs", "--hub", ts.URL}, inputs[0].InputID},
		{"goal", []string{"goal", "--hub", ts.URL, "--action", "dismiss_proposal", "--json"}, `"goalTrail"`},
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

	// 6. ORBIT_TASK_ID fallback without socket resolves taskId cleanly.
	t.Setenv("ORBIT_RUNNER_SOCK", "")
	t.Setenv("ORBIT_TASK_ID", taskID)
	out.Reset()
	errOut.Reset()
	if err := runContext(ctx, []string{"goals", "--hub", ts.URL}, &out, &errOut); err != nil || !strings.Contains(out.String(), "聚焦目标链简化") {
		t.Fatalf("context goals via ORBIT_TASK_ID failed: err=%v out=%s", err, out.String())
	}

	// 7. Outside an active attempt (unmatched whoami or absent socket) with no positional arg returns clear usage error.
	t.Setenv("ORBIT_TASK_ID", "")
	whoamiMatched = false
	for _, sock := range []string{"", whoamiSockPath} {
		t.Setenv("ORBIT_RUNNER_SOCK", sock)
		for _, sub := range []string{"goals", "inputs", "goal"} {
			out.Reset()
			errOut.Reset()
			err := runContext(ctx, []string{sub, "--hub", ts.URL}, &out, &errOut)
			if err == nil || !strings.Contains(err.Error(), "usage: h8o context "+sub) {
				t.Fatalf("expected clear usage error for %s (sock=%q), got err=%v", sub, sock, err)
			}
		}
	}
}
