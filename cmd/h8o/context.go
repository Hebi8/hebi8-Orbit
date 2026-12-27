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
	"strconv"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/mcpserver"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

// resolveActiveWorktreeIdentity queries ORBIT_RUNNER_SOCK /delegate/whoami with os.Getwd()
// (<=150ms fail-open) when running inside an active Orbit worktree.
func resolveActiveWorktreeIdentity(ctx context.Context) (runner.LocalWhoamiResponse, bool) {
	sock := strings.TrimSpace(os.Getenv("ORBIT_RUNNER_SOCK"))
	if sock == "" || sock == "none" {
		return runner.LocalWhoamiResponse{}, false
	}
	cwd, err := os.Getwd()
	if err != nil || strings.TrimSpace(cwd) == "" {
		return runner.LocalWhoamiResponse{}, false
	}
	return queryRunnerWhoami(ctx, sock, cwd, strings.TrimSpace(os.Getenv("ORBIT_TASK_ID")), busHookDefaultTimeout)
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
  h8o context decisions [taskId] [--json]
  h8o context decide [taskId] --rule <id> --change <set_focus|preserve|restrict|replace|release> [options]
  h8o context goals [taskId] [--json]
  h8o context goal <taskId> --action <start|pivot|park|resume|finish> [--title "..."] [--goal-id <id>] [--input <inputId>] [--json]
  h8o context inputs [taskId] [--limit 20] [--json]
  h8o context view [taskId] [--adapter <agy|claude|codex>] [--json]`)
		return nil
	}
	switch args[0] {
	case "decisions", "ls", "list":
		return runContextDecisions(ctx, args[1:], stdout, stderr)
	case "decide", "record", "add":
		return runContextDecide(ctx, args[1:], stdout, stderr)
	case "goals":
		return runContextGoals(ctx, args[1:], stdout, stderr)
	case "goal":
		return runContextGoal(ctx, args[1:], stdout, stderr)
	case "inputs":
		return runContextInputs(ctx, args[1:], stdout, stderr)
	case "view", "working-view":
		return runContextWorkingView(ctx, args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unknown context subcommand %q (expected decisions, decide, goals, goal, inputs, view)", args[0])
	}
}

func runContextDecisions(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("context decisions", flag.ContinueOnError)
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
		return fmt.Errorf("usage: h8o context decisions [taskId] [--json]")
	}
	c := newHubClient(*configDir, *dataDirFlg, *hubURLFlag, *tokenFlag)
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/tasks/"+url.PathEscape(taskID)+"/context/decisions", nil)
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeRawJSON(stdout, raw)
	}
	return printContextDecisionsText(stdout, raw)
}

func runHebi8Decisions(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("hebi8 decisions", flag.ContinueOnError)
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
	c := newHubClient(*configDir, *dataDirFlg, *hubURLFlag, *tokenFlag)
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/hebi8/decisions", nil)
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeRawJSON(stdout, raw)
	}
	return printContextDecisionsText(stdout, raw)
}

func printContextDecisionsText(stdout io.Writer, raw []byte) error {
	var resp protocol.TaskContextDecisionsResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Task %s | tier=%s policy_rev=%d runtime_epoch=%d\n",
		resp.TaskID, resp.Continuity.Tier, resp.Continuity.PolicyRev, resp.Continuity.RuntimeEpoch)
	if resp.Continuity.PromotedFromTier != "" {
		fmt.Fprintf(stdout, "  promoted from %s via %s\n", resp.Continuity.PromotedFromTier, resp.Continuity.PromotedByInputID)
	}
	fmt.Fprintf(stdout, "\nActive Confirmed Decisions (%d):\n", len(resp.ActiveDecisions))
	if len(resp.ActiveDecisions) == 0 {
		fmt.Fprintln(stdout, "  (none)")
	}
	for _, d := range resp.ActiveDecisions {
		scope := d.Scope.Artifact
		if d.Scope.Condition != "" {
			if scope != "" {
				scope += " @ " + d.Scope.Condition
			} else {
				scope = d.Scope.Condition
			}
		}
		if scope == "" {
			scope = "task"
		}
		fmt.Fprintf(stdout, "  - [%s] %s (%s | %s): %s", d.ID, d.RuleID, d.Change, scope, d.Effect.Summary)
		if d.Effect.Why != "" {
			fmt.Fprintf(stdout, " — %s", d.Effect.Why)
		}
		fmt.Fprintln(stdout)
	}
	if len(resp.UnverifiedGaps) > 0 {
		fmt.Fprintf(stdout, "\nUnverified Candidate Gaps (%d):\n", len(resp.UnverifiedGaps))
		for _, g := range resp.UnverifiedGaps {
			fmt.Fprintf(stdout, "  - [%s] %s (%s): %s\n", g.ID, g.RuleID, g.Change, g.Effect.Summary)
		}
	}
	if len(resp.SupersededIDs) > 0 {
		fmt.Fprintf(stdout, "\nSuperseded IDs: %s\n", strings.Join(resp.SupersededIDs, ", "))
	}
	return nil
}

func runContextDecide(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("context decide", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		ruleFlag      = fs.String("rule", "", "rule identifier (e.g. nav-layout, review-entry)")
		changeFlag    = fs.String("change", "", "change kind: set_focus|preserve|restrict|replace|release")
		artifactFlag  = fs.String("artifact", "", "optional scope artifact")
		conditionFlag = fs.String("condition", "", "optional scope condition (e.g. mobile, desktop)")
		summaryFlag   = fs.String("summary", "", "concise decision effect summary")
		whyFlag       = fs.String("why", "", "one-line rationale")
		replacesFlag  = fs.String("replaces", "", "comma-separated decision IDs superseded by this decision")
		inputFlag     = fs.String("input", "", "optional source inputId")
		partFlag      = fs.String("part", "", "optional source partId")
		refFlag       = fs.String("ref", "", "optional quote ref (defaults to turn/<inputId>)")
		rangeFlag     = fs.String("range", "", "optional UTF-8 byte range start:end")
		shaFlag       = fs.String("sha256", "", "optional lowercase SHA-256 hex of quoted slice")
		hubURLFlag    = fs.String("hub", "", "h8o-hub base URL")
		tokenFlag     = fs.String("token", "", "optional auth token")
		configDir     = fs.String("config-dir", "", "orbit config directory")
		dataDirFlg    = fs.String("data-dir", "", "orbit data directory")
		jsonOut       = fs.Bool("json", false, "output JSON")
	)
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	taskID := resolveContextTaskID(ctx, fs.Args())
	if taskID == "" {
		return fmt.Errorf("usage: h8o context decide [taskId] --rule <id> --change <kind> [--summary ...] [--why ...]")
	}
	req := protocol.RecordContextDecisionRequest{
		InputID: strings.TrimSpace(*inputFlag),
		PartID:  strings.TrimSpace(*partFlag),
		RuleID:  strings.TrimSpace(*ruleFlag),
		Scope: protocol.ContextDecisionScope{
			Task:      taskID,
			Artifact:  strings.TrimSpace(*artifactFlag),
			Condition: strings.TrimSpace(*conditionFlag),
		},
		Change: protocol.ContextDecisionChange(strings.TrimSpace(*changeFlag)),
		Effect: protocol.ContextDecisionEffect{
			Summary: strings.TrimSpace(*summaryFlag),
			Why:     strings.TrimSpace(*whyFlag),
		},
	}
	if rawRep := strings.TrimSpace(*replacesFlag); rawRep != "" {
		for _, tok := range strings.Split(rawRep, ",") {
			if id := strings.TrimSpace(tok); id != "" {
				req.Replaces = append(req.Replaces, id)
			}
		}
	}
	if strings.TrimSpace(*rangeFlag) != "" || strings.TrimSpace(*shaFlag) != "" || strings.TrimSpace(*refFlag) != "" {
		parts := strings.Split(strings.TrimSpace(*rangeFlag), ":")
		if len(parts) != 2 {
			return fmt.Errorf("--range must be formatted as start:end")
		}
		start, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
		end, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err1 != nil || err2 != nil {
			return fmt.Errorf("invalid --range %q", *rangeFlag)
		}
		ref := strings.TrimSpace(*refFlag)
		if ref == "" && req.InputID != "" {
			ref = "turn/" + req.InputID
		}
		req.Quote = &protocol.ContextDecisionQuote{
			Ref:        ref,
			RangeBytes: []int{start, end},
			SHA256:     strings.TrimSpace(*shaFlag),
		}
	}

	var raw []byte
	var err error
	envTaskID := strings.TrimSpace(os.Getenv("ORBIT_TASK_ID"))
	if strings.TrimSpace(*hubURLFlag) == "" {
		if sock, tok, ok := useDelegateSocket(*hubURLFlag); ok && (envTaskID == "" || envTaskID == taskID) {
			var payload map[string]any
			b, mErr := json.Marshal(req)
			if mErr != nil {
				return mErr
			}
			if uErr := json.Unmarshal(b, &payload); uErr != nil {
				return uErr
			}
			raw, err = mcpserver.NewSocketBackend(sock, tok).CallDelegate(ctx, "context-decision", payload)
		}
	}
	if raw == nil && err == nil {
		c := newHubClient(*configDir, *dataDirFlg, *hubURLFlag, *tokenFlag)
		headers := runnerContextDecisionHeaders()
		raw, err = c.doJSONWithHeaders(ctx, http.MethodPost, "/api/tasks/"+url.PathEscape(taskID)+"/context/decisions", req, headers)
	}
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeRawJSON(stdout, raw)
	}
	var dec protocol.ContextDecision
	if err := json.Unmarshal(raw, &dec); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Recorded decision %s (rule=%s change=%s authority=%s seq=%d)\n",
		dec.ID, dec.RuleID, dec.Change, dec.Authority, dec.RecordedSeq)
	return nil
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
		actionFlag = fs.String("action", "", "goal action: start|pivot|park|resume|finish")
		titleFlag  = fs.String("title", "", "goal title (required for start and pivot)")
		goalIDFlag = fs.String("goal-id", "", "optional target goalId (for park, resume, or finish)")
		inputFlag  = fs.String("input", "", "optional source inputId")
		hubURLFlag = fs.String("hub", "", "h8o-hub base URL")
		tokenFlag  = fs.String("token", "", "optional auth token")
		configDir  = fs.String("config-dir", "", "orbit config directory")
		dataDirFlg = fs.String("data-dir", "", "orbit data directory")
		jsonOut    = fs.Bool("json", false, "output JSON")
	)
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: h8o context goal <taskId> --action <start|pivot|park|resume|finish> [--title \"...\"] [--goal-id <id>] [--input <inputId>] [--json]")
	}
	taskID := strings.TrimSpace(fs.Arg(0))
	action := protocol.GoalAction(strings.TrimSpace(*actionFlag))
	if !action.IsValid() {
		return fmt.Errorf("invalid --action %q (expected start, pivot, park, resume, or finish)", *actionFlag)
	}
	req := protocol.UpdateTaskGoalRequest{
		Action:  action,
		GoalID:  strings.TrimSpace(*goalIDFlag),
		Title:   strings.TrimSpace(*titleFlag),
		InputID: strings.TrimSpace(*inputFlag),
	}
	c := newHubClient(*configDir, *dataDirFlg, *hubURLFlag, *tokenFlag)
	raw, err := c.doJSON(ctx, http.MethodPost, "/api/tasks/"+url.PathEscape(taskID)+"/context/goals", req)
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

func runContextWorkingView(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("context view", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		adapterFlg = fs.String("adapter", "", "target adapter override (agy|claude|codex)")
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
		return fmt.Errorf("usage: h8o context view [taskId] [--adapter agy] [--json]")
	}
	q := url.Values{}
	if strings.TrimSpace(*adapterFlg) != "" {
		q.Set("adapter", strings.TrimSpace(*adapterFlg))
	}
	path := "/api/tasks/" + url.PathEscape(taskID) + "/context/working-view"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	c := newHubClient(*configDir, *dataDirFlg, *hubURLFlag, *tokenFlag)
	raw, err := c.doJSON(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeRawJSON(stdout, raw)
	}
	var resp protocol.WorkingViewResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "# Working View (%s | tier=%s | total=%d/%d units | task=%d | subject=%d injected=%v)\n\n%s\n",
		resp.TaskID, resp.Tier, resp.TotalUnits, resp.MaxUnits, resp.TaskUnits, resp.SubjectUnits, resp.SubjectInjected, resp.Rendered)
	return nil
}

// runnerContextDecisionHeaders detects Runner-spawned agent execution env vars
// (ORBIT_ATTEMPT_ID, ORBIT_RUNNER_SOCK, ORBIT_DELEGATE_TOKEN, ORBIT_TASK_ID, ORBIT_RUNNER_TOKEN,
// or non-human ORBIT_ACTOR_KIND) and applies downward agent actor scoping so agent CLI
// calls can never inherit direct human operator ExplicitHumanAction authority.
func runnerContextDecisionHeaders() map[string]string {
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
