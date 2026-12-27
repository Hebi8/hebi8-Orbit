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
	"path/filepath"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func runDeliveries(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printDeliveriesUsage(stdout)
		return nil
	}
	switch args[0] {
	case "list", "ls":
		return runDeliveriesList(ctx, args[1:], stdout, stderr)
	case "show", "get":
		return runDeliveriesShow(ctx, args[1:], stdout, stderr)
	case "diff":
		return runDeliveriesDiff(ctx, args[1:], stdout, stderr)
	default:
		if strings.HasPrefix(args[0], "dlv_") {
			return runDeliveriesShow(ctx, args, stdout, stderr)
		}
		printDeliveriesUsage(stderr)
		return fmt.Errorf("unknown deliveries subcommand %q (try: list, show, diff)", args[0])
	}
}

func printDeliveriesUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage:
  h8o deliveries list [--task <taskId>] [--project <projectId>] [--since-hours 168] [--json]
  h8o deliveries show <deliveryId> [--json]
  h8o deliveries diff <deliveryId> [--file <path>] [--stat] [--json]`)
}

func runDeliveriesList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("deliveries list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		taskFlag   = fs.String("task", "", "task ID to list deliveries for")
		projectFlg = fs.String("project", "", "project ID to list recent deliveries for")
		sinceHours = fs.Int("since-hours", 168, "lookback window in hours when listing by --project")
		hubURLFlag = fs.String("hub", "", "h8o-hub base URL")
		tokenFlag  = fs.String("token", "", "optional auth token")
		configDir  = fs.String("config-dir", "", "orbit config directory")
		dataDirFlg = fs.String("data-dir", "", "orbit data directory")
		jsonOut    = fs.Bool("json", false, "output JSON")
	)
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}

	taskID := strings.TrimSpace(*taskFlag)
	projectID := strings.TrimSpace(*projectFlg)
	if taskID == "" && projectID == "" {
		if envTask := strings.TrimSpace(os.Getenv("ORBIT_TASK_ID")); envTask != "" {
			taskID = envTask
		} else if who, ok := resolveActiveWorktreeIdentity(ctx); ok {
			taskID = strings.TrimSpace(who.TaskID)
			projectID = strings.TrimSpace(who.ProjectID)
		}
	}
	if taskID == "" && projectID == "" {
		return fmt.Errorf("usage: h8o deliveries list --task <taskId> | --project <projectId> [--since-hours 168] [--json]")
	}

	c := newHubClient(*configDir, *dataDirFlg, *hubURLFlag, *tokenFlag)
	if taskID != "" {
		raw, err := c.doJSON(ctx, http.MethodGet, "/api/tasks/"+url.PathEscape(taskID)+"/timeline", nil)
		if err != nil {
			return err
		}
		var tl protocol.TaskTimelineResponse
		if err := json.Unmarshal(raw, &tl); err != nil {
			return err
		}
		deliveries := tl.Deliveries
		if deliveries == nil {
			deliveries = []protocol.DeliveryView{}
		}
		effProject := strings.TrimSpace(tl.Task.ProjectID)
		if effProject == "" {
			effProject = projectID
		}
		if *jsonOut {
			outBytes, err := json.Marshal(map[string]any{
				"projectId":  effProject,
				"taskId":     taskID,
				"deliveries": deliveries,
			})
			if err != nil {
				return err
			}
			return writeRawJSON(stdout, outBytes)
		}
		fmt.Fprintf(stdout, "Deliveries for task %s (project=%s, %d):\n", taskID, effProject, len(deliveries))
		if len(deliveries) == 0 {
			fmt.Fprintln(stdout, "  (none)")
			return nil
		}
		for _, d := range deliveries {
			fmt.Fprintf(stdout, "  - %s %s..%s (+%d/-%d) %s\n",
				d.DeliveryID, shortSHA(d.BaseSHA), shortSHA(d.HeadSHA), d.Manifest.Insertions, d.Manifest.Deletions, strings.TrimSpace(d.Summary))
		}
		return nil
	}

	hours := *sinceHours
	if hours <= 0 {
		hours = 168
	}
	raw, err := c.doJSON(ctx, http.MethodPost, "/api/pa/brief", protocol.PABriefRequest{
		SinceHours: hours,
		ProjectID:  projectID,
	})
	if err != nil {
		return err
	}
	var brief protocol.PABriefResponse
	if err := json.Unmarshal(raw, &brief); err != nil {
		return err
	}
	deliveries := brief.RecentDeliveries
	if deliveries == nil {
		deliveries = []protocol.DeliveryView{}
	}
	if *jsonOut {
		outBytes, err := json.Marshal(map[string]any{
			"projectId":  projectID,
			"sinceHours": hours,
			"deliveries": deliveries,
		})
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, outBytes)
	}
	fmt.Fprintf(stdout, "Recent deliveries for project %s (last %dh, %d):\n", projectID, hours, len(deliveries))
	if len(deliveries) == 0 {
		fmt.Fprintln(stdout, "  (none)")
		return nil
	}
	for _, d := range deliveries {
		fmt.Fprintf(stdout, "  - %s task=%s %s..%s (+%d/-%d) %s\n",
			d.DeliveryID, d.TaskID, shortSHA(d.BaseSHA), shortSHA(d.HeadSHA), d.Manifest.Insertions, d.Manifest.Deletions, strings.TrimSpace(d.Summary))
	}
	return nil
}

func runDeliveriesShow(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("deliveries show", flag.ContinueOnError)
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
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: h8o deliveries show <deliveryId> [--json]")
	}
	deliveryID := strings.TrimSpace(fs.Arg(0))
	if deliveryID == "" {
		return fmt.Errorf("deliveryId is required")
	}

	c := newHubClient(*configDir, *dataDirFlg, *hubURLFlag, *tokenFlag)
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/deliveries/"+url.PathEscape(deliveryID), nil)
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeRawJSON(stdout, raw)
	}

	var detail protocol.DeliveryDetailResponse
	if err := json.Unmarshal(raw, &detail); err != nil {
		return err
	}
	dlv := detail.Delivery
	header := fmt.Sprintf("Delivery %s project=%s task=%s", dlv.DeliveryID, dlv.ProjectID, dlv.TaskID)
	if strings.TrimSpace(dlv.AttemptID) != "" {
		header += " attempt=" + strings.TrimSpace(dlv.AttemptID)
	}
	fmt.Fprintln(stdout, header)

	rangeLine := fmt.Sprintf("  Range:   %s..%s", shortSHA(dlv.BaseSHA), shortSHA(dlv.HeadSHA))
	fmt.Fprintln(stdout, rangeLine)

	if s := strings.TrimSpace(dlv.Summary); s != "" {
		fmt.Fprintf(stdout, "  Summary: %s\n", s)
	}
	ins, del := sumDiffFileStats(detail.DiffFiles, dlv.Manifest)
	fmt.Fprintf(stdout, "  Files (%d, +%d/-%d):\n", len(detail.DiffFiles), ins, del)
	printDiffFileStats(stdout, detail.DiffFiles, "    ")
	return nil
}

func runDeliveriesDiff(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("deliveries diff", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		fileFlag   = fs.String("file", "", "filter diff to a single file path")
		statFlag   = fs.Bool("stat", false, "show changed file stats instead of patch diff")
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
		return fmt.Errorf("usage: h8o deliveries diff <deliveryId> [--file <path>] [--stat] [--json]")
	}
	deliveryID := strings.TrimSpace(fs.Arg(0))
	if deliveryID == "" {
		return fmt.Errorf("deliveryId is required")
	}

	path := "/api/deliveries/" + url.PathEscape(deliveryID) + "/diff"
	if *fileFlag != "" {
		q := url.Values{}
		q.Set("file", *fileFlag)
		path += "?" + q.Encode()
	}

	c := newHubClient(*configDir, *dataDirFlg, *hubURLFlag, *tokenFlag)
	raw, err := c.doJSON(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeRawJSON(stdout, raw)
	}

	var diffResp protocol.DeliveryDiffResponse
	if err := json.Unmarshal(raw, &diffResp); err != nil {
		return err
	}
	if *statFlag {
		files := filterDiffFileStats(diffResp.Files, *fileFlag)
		ins, del := sumDiffFileStats(files, protocol.DeliveryManifest{})
		fmt.Fprintf(stdout, "Delivery %s (%s..%s): %d files, +%d/-%d\n",
			diffResp.DeliveryID, shortSHA(diffResp.BaseSHA), shortSHA(diffResp.HeadSHA), len(files), ins, del)
		printDiffFileStats(stdout, files, "  ")
		return nil
	}
	if diffResp.DiffText == "" {
		return nil
	}
	text := diffResp.DiffText
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	_, err = io.WriteString(stdout, text)
	return err
}

func filterDiffFileStats(files []protocol.DiffFileStat, fileFilter string) []protocol.DiffFileStat {
	if fileFilter == "" {
		return files
	}
	target := filepath.ToSlash(filepath.Clean(fileFilter))
	matched := make([]protocol.DiffFileStat, 0, 1)
	for _, f := range files {
		if f.Path == target || (f.OldPath != "" && f.OldPath == target) {
			matched = append(matched, f)
		}
	}
	return matched
}

func sumDiffFileStats(files []protocol.DiffFileStat, manifest protocol.DeliveryManifest) (int, int) {
	if len(files) == 0 {
		return manifest.Insertions, manifest.Deletions
	}
	var ins, del int
	for _, f := range files {
		ins += f.Insertions
		del += f.Deletions
	}
	return ins, del
}

func printDiffFileStats(w io.Writer, files []protocol.DiffFileStat, indent string) {
	if len(files) == 0 {
		fmt.Fprintf(w, "%s(no changed files)\n", indent)
		return
	}
	for _, f := range files {
		label := f.Path
		if f.OldPath != "" && f.OldPath != f.Path {
			label = f.OldPath + " -> " + f.Path
		}
		stat := fmt.Sprintf("+%d/-%d", f.Insertions, f.Deletions)
		if f.Binary {
			stat = "binary"
		}
		if f.Status != "" {
			fmt.Fprintf(w, "%s[%s] %-10s %s\n", indent, f.Status, stat, label)
		} else {
			fmt.Fprintf(w, "%s%-10s %s\n", indent, stat, label)
		}
	}
}
