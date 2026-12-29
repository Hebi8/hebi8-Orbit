package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func runBg(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printBgUsage(stdout)
		return nil
	}
	switch args[0] {
	case "run":
		return runBgRun(ctx, args[1:], stdout, stderr)
	case "ls", "list":
		return runBgList(ctx, args[1:], stdout, stderr)
	case "status":
		return runBgStatus(ctx, args[1:], stdout, stderr)
	case "logs", "log":
		return runBgLogs(ctx, args[1:], stdout, stderr)
	case "kill", "stop", "cancel":
		return runBgKill(ctx, args[1:], stdout, stderr)
	default:
		printBgUsage(stderr)
		return fmt.Errorf("unknown bg subcommand %q (expected run, ls, status, logs, kill)", args[0])
	}
}

func printBgUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage:
  h8o bg run [--timeout 30m] [--label "..."] [--task <taskId>] [--cwd <dir>] [--json] [--] <cmd> [args...]
  h8o bg ls [--task <taskId>] [--cwd <dir>] [--json]                              (alias: list)
  h8o bg status <jobId> [--task <taskId>] [--cwd <dir>] [--json]
  h8o bg logs <jobId> [--tail 80] [--task <taskId>] [--cwd <dir>] [--json]
  h8o bg kill <jobId> [--reason "..."] [--task <taskId>] [--cwd <dir>] [--json]   (aliases: stop, cancel)

Examples:
  h8o bg run --timeout 20m --label "go test" -- go test -race ./...
  h8o bg run -- sh -c 'make test && make build'
  h8o bg run "make test && make build"`)
}

func resolveBgSocketPath() (string, error) {
	sock := strings.TrimSpace(os.Getenv("ORBIT_RUNNER_SOCK"))
	if sock == "" || sock == "none" {
		return "", fmt.Errorf("ORBIT_RUNNER_SOCK is not set; h8o bg requires an active Orbit runner session")
	}
	return sock, nil
}

func resolveBgCWD(cwdFlag string) (string, error) {
	wd, wdErr := os.Getwd()
	raw := strings.TrimSpace(cwdFlag)
	if raw == "" {
		if wdErr != nil {
			return "", wdErr
		}
		raw = wd
	} else if !filepath.IsAbs(raw) && wdErr == nil && wd != "" {
		raw = filepath.Join(wd, raw)
	}
	if abs, err := filepath.Abs(raw); err == nil {
		return abs, nil
	}
	return raw, nil
}

func resolveBgTaskID(taskFlag string) string {
	if v := strings.TrimSpace(taskFlag); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("ORBIT_TASK_ID"))
}

func parseBgTimeoutSec(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	var sec int
	if n, err := strconv.Atoi(raw); err == nil {
		sec = n
	} else {
		d, dErr := time.ParseDuration(raw)
		if dErr != nil {
			return 0, fmt.Errorf("invalid --timeout %q (use duration like 30m, 2h, 90s or seconds): %w", raw, dErr)
		}
		sec = int(d / time.Second)
		if d > 0 && sec == 0 {
			sec = 1
		}
	}
	if sec <= 0 {
		return 0, fmt.Errorf("--timeout must be positive (got %q)", raw)
	}
	if sec > 4*60*60 {
		return 0, fmt.Errorf("--timeout exceeds maximum 4h (got %q)", raw)
	}
	return sec, nil
}

func normalizeBgCommandArgs(args []string) ([]string, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("command is required")
	}
	if len(args) == 1 {
		single := strings.TrimSpace(args[0])
		if single == "" {
			return nil, fmt.Errorf("command is required")
		}
		if looksLikeShellCommand(single) {
			if fi, err := os.Stat(single); err != nil || fi.IsDir() {
				if runtime.GOOS == "windows" {
					return []string{"cmd", "/C", single}, nil
				}
				return []string{"sh", "-c", single}, nil
			}
		}
		return []string{single}, nil
	}
	if strings.TrimSpace(args[0]) == "" {
		return nil, fmt.Errorf("command executable cannot be empty")
	}
	return append([]string(nil), args...), nil
}

func looksLikeShellCommand(s string) bool {
	return strings.ContainsAny(s, " \t\n|&;<>()$`'\"*?=~")
}

func postRunnerBgSocket(ctx context.Context, sockPath, action string, reqBody any) ([]byte, error) {
	rawReq, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", sockPath)
			},
		},
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/bg/"+action, bytes.NewReader(rawReq))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("connect runner socket %s: %w", sockPath, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr struct {
			Error string `json:"error"`
		}
		msg := strings.TrimSpace(string(respBytes))
		if json.Unmarshal(respBytes, &apiErr) == nil && strings.TrimSpace(apiErr.Error) != "" {
			msg = strings.TrimSpace(apiErr.Error)
		}
		return nil, fmt.Errorf("runner bg %s failed (%d): %s", action, resp.StatusCode, msg)
	}
	return respBytes, nil
}

func runBgRun(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bg run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		timeoutFlag = fs.String("timeout", "", "max runtime before timeout termination (default 30m, max 4h)")
		labelFlag   = fs.String("label", "", "optional human-readable label for the job")
		taskFlag    = fs.String("task", "", "optional task ID override (needed when multiple sessions share an in-place dir)")
		cwdFlag     = fs.String("cwd", "", "working directory inside the active worktree (default: current directory)")
		jsonOut     = fs.Bool("json", false, "output JSON")
	)
	// Use standard fs.Parse (not parseFlagsPermuted) so command flags after `<cmd>` or `--`
	// belong to the child command instead of `h8o bg run`.
	if err := fs.Parse(args); err != nil {
		return err
	}
	cmdArgs, err := normalizeBgCommandArgs(fs.Args())
	if err != nil {
		return fmt.Errorf("usage: h8o bg run [--timeout 30m] [--label \"...\"] [--task <taskId>] [--cwd <dir>] [--json] [--] <cmd> [args...]")
	}
	timeoutSec, err := parseBgTimeoutSec(*timeoutFlag)
	if err != nil {
		return err
	}
	sock, err := resolveBgSocketPath()
	if err != nil {
		return err
	}
	cwd, err := resolveBgCWD(*cwdFlag)
	if err != nil {
		return err
	}

	req := protocol.BgRunRequest{
		TaskID:     resolveBgTaskID(*taskFlag),
		CWD:        cwd,
		Command:    cmdArgs,
		Label:      strings.TrimSpace(*labelFlag),
		TimeoutSec: timeoutSec,
	}
	raw, err := postRunnerBgSocket(ctx, sock, "run", req)
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeRawJSON(stdout, raw)
	}
	var resp protocol.BgRunResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	j := resp.Job
	fmt.Fprintf(stdout, "Started background job %s (pid=%d, task=%s, timeout=%s)\n",
		j.JobID, j.PID, j.TaskID, (time.Duration(j.TimeoutSec) * time.Second).String())
	if j.Label != "" {
		fmt.Fprintf(stdout, "  Label:   %s\n", j.Label)
	}
	fmt.Fprintf(stdout, "  Command: %s\n", strings.Join(j.Command, " "))
	fmt.Fprintf(stdout, "  Log:     %s\n", j.LogPath)
	return nil
}

func runBgList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bg ls", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		taskFlag = fs.String("task", "", "optional task ID override")
		cwdFlag  = fs.String("cwd", "", "working directory inside the active worktree")
		jsonOut  = fs.Bool("json", false, "output JSON")
	)
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	sock, err := resolveBgSocketPath()
	if err != nil {
		return err
	}
	cwd, err := resolveBgCWD(*cwdFlag)
	if err != nil {
		return err
	}
	raw, err := postRunnerBgSocket(ctx, sock, "list", protocol.BgListRequest{
		TaskID: resolveBgTaskID(*taskFlag),
		CWD:    cwd,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeRawJSON(stdout, raw)
	}
	var resp protocol.BgListResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	if len(resp.Jobs) == 0 {
		fmt.Fprintf(stdout, "No background jobs for task %s\n", resp.TaskID)
		return nil
	}
	for _, j := range resp.Jobs {
		exitStr := "-"
		if j.ExitCode != nil {
			exitStr = strconv.Itoa(*j.ExitCode)
		}
		desc := j.Label
		if desc == "" {
			desc = strings.Join(j.Command, " ")
		}
		fmt.Fprintf(stdout, "%-29s  %-9s  exit=%-4s  dur=%-8s  %s\n",
			j.JobID, j.State, exitStr, formatCLIBgDuration(j.DurationMs), desc)
	}
	return nil
}

func runBgStatus(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bg status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		taskFlag = fs.String("task", "", "optional task ID override")
		cwdFlag  = fs.String("cwd", "", "working directory inside the active worktree")
		jsonOut  = fs.Bool("json", false, "output JSON")
	)
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) < 1 || strings.TrimSpace(fs.Args()[0]) == "" {
		return fmt.Errorf("usage: h8o bg status <jobId> [--task <taskId>] [--cwd <dir>] [--json]")
	}
	sock, err := resolveBgSocketPath()
	if err != nil {
		return err
	}
	cwd, err := resolveBgCWD(*cwdFlag)
	if err != nil {
		return err
	}
	raw, err := postRunnerBgSocket(ctx, sock, "status", protocol.BgStatusRequest{
		TaskID: resolveBgTaskID(*taskFlag),
		CWD:    cwd,
		JobID:  strings.TrimSpace(fs.Args()[0]),
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeRawJSON(stdout, raw)
	}
	var j protocol.BgJobView
	if err := json.Unmarshal(raw, &j); err != nil {
		return err
	}
	exitStr := "-"
	if j.ExitCode != nil {
		exitStr = strconv.Itoa(*j.ExitCode)
	}
	fmt.Fprintf(stdout, "Job %s [%s] (task=%s, pid=%d, exit=%s, dur=%s)\n",
		j.JobID, j.State, j.TaskID, j.PID, exitStr, formatCLIBgDuration(j.DurationMs))
	if j.Label != "" {
		fmt.Fprintf(stdout, "  Label:   %s\n", j.Label)
	}
	fmt.Fprintf(stdout, "  Command: %s\n", strings.Join(j.Command, " "))
	fmt.Fprintf(stdout, "  CWD:     %s\n", j.CWD)
	fmt.Fprintf(stdout, "  Log:     %s (%d bytes, truncated=%v)\n", j.LogPath, j.TotalBytes, j.LogTruncated)
	if j.Error != "" {
		fmt.Fprintf(stdout, "  Error:   %s\n", j.Error)
	}
	return nil
}

func runBgLogs(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bg logs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		tailFlag = fs.Int("tail", 80, "number of trailing lines to display (max 500)")
		taskFlag = fs.String("task", "", "optional task ID override")
		cwdFlag  = fs.String("cwd", "", "working directory inside the active worktree")
		jsonOut  = fs.Bool("json", false, "output JSON")
	)
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) < 1 || strings.TrimSpace(fs.Args()[0]) == "" {
		return fmt.Errorf("usage: h8o bg logs <jobId> [--tail 80] [--task <taskId>] [--cwd <dir>] [--json]")
	}
	sock, err := resolveBgSocketPath()
	if err != nil {
		return err
	}
	cwd, err := resolveBgCWD(*cwdFlag)
	if err != nil {
		return err
	}
	raw, err := postRunnerBgSocket(ctx, sock, "logs", protocol.BgLogsRequest{
		TaskID: resolveBgTaskID(*taskFlag),
		CWD:    cwd,
		JobID:  strings.TrimSpace(fs.Args()[0]),
		Tail:   *tailFlag,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeRawJSON(stdout, raw)
	}
	var resp protocol.BgLogsResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Job %s [%s] | log=%s (%d bytes, truncated=%v)\n",
		resp.JobID, resp.State, resp.LogPath, resp.TotalBytes, resp.LogTruncated)
	if resp.Content != "" {
		fmt.Fprint(stdout, resp.Content)
		if !strings.HasSuffix(resp.Content, "\n") {
			fmt.Fprintln(stdout)
		}
	}
	return nil
}

func runBgKill(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bg kill", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		reasonFlag = fs.String("reason", "", "optional reason for killing the job")
		taskFlag   = fs.String("task", "", "optional task ID override")
		cwdFlag    = fs.String("cwd", "", "working directory inside the active worktree")
		jsonOut    = fs.Bool("json", false, "output JSON")
	)
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) < 1 || strings.TrimSpace(fs.Args()[0]) == "" {
		return fmt.Errorf("usage: h8o bg kill <jobId> [--reason \"...\"] [--task <taskId>] [--cwd <dir>] [--json]")
	}
	sock, err := resolveBgSocketPath()
	if err != nil {
		return err
	}
	cwd, err := resolveBgCWD(*cwdFlag)
	if err != nil {
		return err
	}
	raw, err := postRunnerBgSocket(ctx, sock, "kill", protocol.BgKillRequest{
		TaskID: resolveBgTaskID(*taskFlag),
		CWD:    cwd,
		JobID:  strings.TrimSpace(fs.Args()[0]),
		Reason: strings.TrimSpace(*reasonFlag),
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeRawJSON(stdout, raw)
	}
	var resp protocol.BgKillResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	if resp.AlreadyStopped {
		fmt.Fprintf(stdout, "Background job %s already stopped (state=%s)\n", resp.Job.JobID, resp.Job.State)
		return nil
	}
	fmt.Fprintf(stdout, "Killed background job %s (state=%s)\n", resp.Job.JobID, resp.Job.State)
	return nil
}

func formatCLIBgDuration(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	d := time.Duration(ms) * time.Millisecond
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return d.Truncate(time.Second).String()
}
