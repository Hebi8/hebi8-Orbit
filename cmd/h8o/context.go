package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/mcpserver"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

// resolveActiveWorktreeIdentity queries ORBIT_RUNNER_SOCK /delegate/whoami with os.Getwd()
// (<=150ms fail-open) when running inside an active Orbit worktree.
func resolveActiveWorktreeIdentity(ctx context.Context) (runner.LocalWhoamiResponse, bool) {
	return resolveActiveWorktreeIdentityWithTaskHint(ctx, strings.TrimSpace(os.Getenv("ORBIT_TASK_ID")))
}

func resolveActiveWorktreeIdentityWithTaskHint(ctx context.Context, taskHint string) (runner.LocalWhoamiResponse, bool) {
	sock := strings.TrimSpace(os.Getenv("ORBIT_RUNNER_SOCK"))
	if sock == "" || sock == "none" {
		return runner.LocalWhoamiResponse{}, false
	}
	cwd, err := os.Getwd()
	if err != nil || strings.TrimSpace(cwd) == "" {
		return runner.LocalWhoamiResponse{}, false
	}
	return queryRunnerWhoami(ctx, sock, cwd, taskHint, busHookDefaultTimeout)
}

// resolveContextTaskID resolves the target taskId from positional args, ORBIT_TASK_ID,
// or /delegate/whoami on ORBIT_RUNNER_SOCK for the current working directory.
func resolveContextTaskID(ctx context.Context, args []string) string {
	if len(args) > 0 {
		if tid := strings.TrimSpace(args[0]); tid != "" {
			return tid
		}
	}
	if tid := strings.TrimSpace(os.Getenv("ORBIT_TASK_ID")); tid != "" {
		return tid
	}
	if who, ok := resolveActiveWorktreeIdentity(ctx); ok {
		return strings.TrimSpace(who.TaskID)
	}
	return ""
}

func runContext(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprintln(stdout, `Usage:
  h8o context goals [taskId] [--json]
  h8o context goal [taskId] --action <start|pivot|park|resume|finish|dismiss_proposal> [--title "..."] [--goal-id <id>] [--propose] [--input <inputId>] [--json]
  h8o context inputs [taskId] [--limit 20] [--json]`)
		return nil
	}
	switch args[0] {
	case "goals":
		return runContextGoals(ctx, args[1:], stdout, stderr)
	case "goal":
		return runContextGoal(ctx, args[1:], stdout, stderr)
	case "inputs":
		return runContextInputs(ctx, args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unknown context subcommand %q (expected goals, goal, inputs)", args[0])
	}
}

func runContextGoals(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("context goals", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		hubURLFlag = fs.String("hub", "", "h8o-hub base URL")
		tokenFlag  = fs.String("token", "", "optional auth token")
		configDir  = fs.String("config-dir", "", "orbit config directory")
		dataDirFlg = fs.String("data-dir", "", "orbit data directory")
		jsonOut    = fs.Bool("json", false, "output JSON")
	)
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	taskID := resolveContextTaskID(ctx, fs.Args())
	if taskID == "" {
		return fmt.Errorf("usage: h8o context goals [taskId] [--json]")
	}
	c := newHubClient(*configDir, *dataDirFlg, *hubURLFlag, *tokenFlag)
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/tasks/"+url.PathEscape(taskID)+"/context/goals", nil)
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeRawJSON(stdout, raw)
	}
	return printContextGoalsText(stdout, taskID, raw)
}

func runContextGoal(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("context goal", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		actionFlag  = fs.String("action", "", "goal action: start|pivot|park|resume|finish|dismiss_proposal")
		titleFlag   = fs.String("title", "", "goal title (required for start and pivot)")
		goalIDFlag  = fs.String("goal-id", "", "optional target goalId (for park, resume, pivot, or finish)")
		proposeFlag = fs.Bool("propose", false, "propose a goal update for human confirmation (start|pivot only)")
		inputFlag   = fs.String("input", "", "optional source inputId")
		hubURLFlag  = fs.String("hub", "", "h8o-hub base URL")
		tokenFlag   = fs.String("token", "", "optional auth token")
		configDir   = fs.String("config-dir", "", "orbit config directory")
		dataDirFlg  = fs.String("data-dir", "", "orbit data directory")
		jsonOut     = fs.Bool("json", false, "output JSON")
	)
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	positionalTaskID := ""
	if len(fs.Args()) > 0 {
		positionalTaskID = strings.TrimSpace(fs.Args()[0])
	}
	sock := strings.TrimSpace(os.Getenv("ORBIT_RUNNER_SOCK"))
	tok := strings.TrimSpace(os.Getenv("ORBIT_DELEGATE_TOKEN"))
	envTaskID := strings.TrimSpace(os.Getenv("ORBIT_TASK_ID"))

	// Inside a Runner-spawned agent shell without an explicit --hub override, ALWAYS route
	// through ORBIT_RUNNER_SOCK /delegate/context-goal (supporting both MCP delegate tokens
	// and tokenless CWD-resolved active attempts) and NEVER fall back to direct Hub HTTP.
	if sock != "" && sock != "none" && strings.TrimSpace(*hubURLFlag) == "" {
		action := protocol.GoalAction(strings.TrimSpace(*actionFlag))
		if !action.IsValid() {
			return fmt.Errorf("invalid --action %q (expected start, pivot, park, resume, finish, or dismiss_proposal)", *actionFlag)
		}
		payload := map[string]any{
			"action": action,
		}
		if v := strings.TrimSpace(*goalIDFlag); v != "" {
			payload["goalId"] = v
		}
		if v := strings.TrimSpace(*titleFlag); v != "" {
			payload["title"] = v
		}
		if v := strings.TrimSpace(*inputFlag); v != "" {
			payload["inputId"] = v
		}
		if *proposeFlag {
			payload["propose"] = true
		}
		targetTaskID := positionalTaskID
		if targetTaskID == "" {
			targetTaskID = envTaskID
		}
		if targetTaskID != "" {
			payload["taskId"] = targetTaskID
		}
		if tok == "" {
			if cwd, cwdErr := os.Getwd(); cwdErr == nil && strings.TrimSpace(cwd) != "" {
				payload["cwd"] = cwd
			}
		}
		raw, err := mcpserver.NewSocketBackend(sock, tok).CallDelegate(ctx, "context-goal", payload)
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeRawJSON(stdout, raw)
		}
		displayTaskID := targetTaskID
		if displayTaskID == "" {
			if who, ok := resolveActiveWorktreeIdentityWithTaskHint(ctx, ""); ok {
				displayTaskID = strings.TrimSpace(who.TaskID)
			}
		}
		return printContextGoalsText(stdout, displayTaskID, raw)
	}

	var who runner.LocalWhoamiResponse
	var hasWho bool
	if sock != "" && sock != "none" {
		who, hasWho = resolveActiveWorktreeIdentityWithTaskHint(ctx, "")
	}
	taskID := positionalTaskID
	if taskID == "" {
		if hasWho {
			taskID = strings.TrimSpace(who.TaskID)
		}
		if taskID == "" {
			taskID = envTaskID
		}
	}
	if taskID == "" {
		return fmt.Errorf("usage: h8o context goal [taskId] --action <start|pivot|park|resume|finish|dismiss_proposal> [--title \"...\"] [--goal-id <id>] [--propose] [--input <inputId>] [--json]")
	}
	if hasWho && strings.TrimSpace(who.TaskID) != "" && taskID != strings.TrimSpace(who.TaskID) {
		return fmt.Errorf("hub HTTP 403: cannot modify goal trail of another task (%s != %s)", taskID, strings.TrimSpace(who.TaskID))
	}
	action := protocol.GoalAction(strings.TrimSpace(*actionFlag))
	if !action.IsValid() {
		return fmt.Errorf("invalid --action %q (expected start, pivot, park, resume, finish, or dismiss_proposal)", *actionFlag)
	}
	req := protocol.UpdateTaskGoalRequest{
		Action:  action,
		GoalID:  strings.TrimSpace(*goalIDFlag),
		Title:   strings.TrimSpace(*titleFlag),
		InputID: strings.TrimSpace(*inputFlag),
		Propose: *proposeFlag,
	}

	var extraHeaders map[string]string
	if hasWho && strings.TrimSpace(who.AttemptID) != "" && strings.TrimSpace(os.Getenv("ORBIT_ATTEMPT_ID")) == "" {
		extraHeaders = map[string]string{"X-Orbit-Attempt-Id": strings.TrimSpace(who.AttemptID)}
	}
	c := newHubClient(*configDir, *dataDirFlg, *hubURLFlag, *tokenFlag)
	raw, err := c.doJSONWithHeaders(ctx, http.MethodPost, "/api/tasks/"+url.PathEscape(taskID)+"/context/goals", req, extraHeaders)
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeRawJSON(stdout, raw)
	}
	return printContextGoalsText(stdout, taskID, raw)
}

func printContextGoalsText(stdout io.Writer, taskID string, raw []byte) error {
	var view protocol.GoalTrailView
	if err := json.Unmarshal(raw, &view); err != nil {
		return err
	}
	activeLabel := view.ActiveGoalID
	if activeLabel == "" {
		activeLabel = "(none)"
	}
	fmt.Fprintf(stdout, "Task %s | active_goal=%s | goals=%d\n", taskID, activeLabel, len(view.GoalTrail))
	if view.PendingProposal != nil {
		fmt.Fprintf(stdout, "  Pending proposal [%s] (%s by %s): %s\n",
			view.PendingProposal.ID, view.PendingProposal.Action, view.PendingProposal.ProposedBy, view.PendingProposal.Title)
	}
	if len(view.GoalTrail) == 0 {
		fmt.Fprintln(stdout, "  (none)")
		return nil
	}
	for _, g := range view.GoalTrail {
		marker := " "
		if g.ID == view.ActiveGoalID && g.State == protocol.GoalStateActive {
			marker = "*"
		}
		fmt.Fprintf(stdout, "  %s [%s] (%s) %s", marker, g.ID, g.State, g.Title)
		if g.PreviousGoalID != "" {
			fmt.Fprintf(stdout, " [prev=%s]", g.PreviousGoalID)
		}
		if g.InputID != "" {
			fmt.Fprintf(stdout, " [input=%s]", g.InputID)
		}
		fmt.Fprintln(stdout)
	}
	return nil
}

func runContextInputs(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("context inputs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		limitFlag  = fs.Int("limit", 20, "max inputs to show")
		hubURLFlag = fs.String("hub", "", "h8o-hub base URL")
		tokenFlag  = fs.String("token", "", "optional auth token")
		configDir  = fs.String("config-dir", "", "orbit config directory")
		dataDirFlg = fs.String("data-dir", "", "orbit data directory")
		jsonOut    = fs.Bool("json", false, "output JSON")
	)
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	taskID := resolveContextTaskID(ctx, fs.Args())
	if taskID == "" {
		return fmt.Errorf("usage: h8o context inputs [taskId] [--limit 20] [--json]")
	}
	c := newHubClient(*configDir, *dataDirFlg, *hubURLFlag, *tokenFlag)
	raw, err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/api/tasks/%s/context/inputs?limit=%d", url.PathEscape(taskID), *limitFlag), nil)
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeRawJSON(stdout, raw)
	}
	var resp protocol.TaskContextInputsResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	for _, inp := range resp.Inputs {
		fmt.Fprintf(stdout, "[%s] turn=%d actor=%s provenance=%s verified_human=%v parts=%d\n",
			inp.InputID, inp.TurnNo, inp.ActorKind, inp.Provenance, inp.HasVerifiedHuman, len(inp.Parts))
		for _, pt := range inp.Parts {
			fmt.Fprintf(stdout, "  - %s kind=%s trusted=%v bytes=[%d:%d] sha256=%s\n",
				pt.PartID, pt.Kind, pt.Trusted, pt.StartByte, pt.EndByte, pt.SHA256)
		}
	}
	return nil
}

// runnerActorScopeHeaders detects Runner-spawned agent execution env vars
// (ORBIT_ATTEMPT_ID, ORBIT_RUNNER_SOCK, ORBIT_DELEGATE_TOKEN, ORBIT_TASK_ID, ORBIT_RUNNER_TOKEN,
// or non-human ORBIT_ACTOR_KIND) and applies downward agent actor scoping so agent CLI
// calls never inherit direct human operator authority.
func runnerActorScopeHeaders() map[string]string {
	attemptID := strings.TrimSpace(os.Getenv("ORBIT_ATTEMPT_ID"))
	runnerSock := strings.TrimSpace(os.Getenv("ORBIT_RUNNER_SOCK"))
	delegateTok := strings.TrimSpace(os.Getenv("ORBIT_DELEGATE_TOKEN"))
	taskID := strings.TrimSpace(os.Getenv("ORBIT_TASK_ID"))
	runnerTok := strings.TrimSpace(os.Getenv("ORBIT_RUNNER_TOKEN"))
	actorKind := strings.ToLower(strings.TrimSpace(os.Getenv("ORBIT_ACTOR_KIND")))

	isRunnerAgent := attemptID != "" || runnerSock != "" || delegateTok != "" || taskID != "" || runnerTok != ""
	if !isRunnerAgent && (actorKind == "" || actorKind == "human") {
		return nil
	}
	headers := map[string]string{}
	switch actorKind {
	case "pa", "agent", "system":
		headers["X-Orbit-Actor-Kind"] = actorKind
	default:
		headers["X-Orbit-Actor-Kind"] = string(protocol.ActorAgent)
	}
	if attemptID != "" {
		headers["X-Orbit-Attempt-Id"] = attemptID
	}
	return headers
}
