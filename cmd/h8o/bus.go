package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/mcpserver"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

const (
	busHookMaxTimeout     = 150 * time.Millisecond
	busHookDefaultTimeout = 120 * time.Millisecond
)

func runBus(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printBusUsage(stdout)
		return nil
	}
	switch args[0] {
	case "status":
		return runBusStatus(ctx, args[1:], stdout, stderr)
	case "say":
		return runBusSay(ctx, args[1:], stdout, stderr)
	case "read":
		return runBusRead(ctx, args[1:], stdout, stderr)
	case "news":
		return runBusNews(ctx, args[1:], stdout, stderr)
	case "subscribe", "sub":
		return runBusSubscribe(ctx, args[1:], stdout, stderr)
	case "ingest":
		return runBusIngest(ctx, args[1:], stdout, stderr)
	case "rss":
		return runBusRSS(ctx, args[1:], stdout, stderr)
	case "github", "gh":
		return runBusGitHub(ctx, args[1:], stdout, stderr)
	case "schedule", "sched":
		return runBusSchedule(ctx, args[1:], stdout, stderr)
	case "gate", "gates":
		return runBusGate(ctx, args[1:], stdout, stderr)
	case "webhook", "webhooks":
		return runBusWebhook(ctx, args[1:], stdout, stderr)
	case "presence":
		return runBusPresence(ctx, args[1:], stdout, stderr)
	case "hook-check":
		return runBusHookCheck(ctx, args[1:], stdout, stderr)
	case "agy-hook":
		return runBusAgyHook(ctx, args[1:], os.Stdin, stdout)
	default:
		printBusUsage(stderr)
		return fmt.Errorf("unknown bus subcommand %q", args[0])
	}
}

func printBusUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage:
  h8o bus status [--hub <url>] [--json]
  h8o bus presence [online|sleeping|away|focus] [--note "..."] [--hub <url>] [--json]
  h8o bus say [--end] [--edit-of <eventId>] --to <user|@parent|taskId|@all|@alls|@proj:<id>|@tag:<tag>> [--body "..."] [--item "..."] [--detail "..."] [--spoken "..."] [--reply-to <msgId>] [--priority normal|urgent] [--wake] [--claim-check <json-or-ref>] [--idempotency-key <k>] [--json]
  h8o bus read [--mailbox <id>] [--msg-id <msgId>] [--limit 20] [--include-read] [--json]
  h8o bus news [--mailbox <id>] [--topic <id>] [--limit 30] [--peek] [--json]
  h8o bus subscribe <list|subscribe|unsubscribe|add_rss|add_github|post_topic|cron> [flags]
  h8o bus ingest (--topic <id> --title "..." [--summary "..."] | --to <taskId> --body "...") [flags]
  h8o bus rss <upsert|list|poll-now> [flags]
  h8o bus github <list|upsert|poll-now|delete> [flags]
  h8o bus schedule <create|list|cancel> [flags]
  h8o bus gate <create|list|signal|cancel> [flags]
  h8o bus webhook <upsert|list|delete> [flags]
  h8o bus hook-check [--format text|claude-hook] [--timeout 120ms] [--peek]
  h8o bus agy-hook [--timeout 120ms]`)
}

type busCommonFlags struct {
	hubURL    *string
	token     *string
	configDir *string
	dataDir   *string
	jsonOut   *bool
}

func registerBusCommonFlags(fs *flag.FlagSet) busCommonFlags {
	return busCommonFlags{
		hubURL:    fs.String("hub", "", "h8o-hub base URL (forces Hub REST mode)"),
		token:     fs.String("token", "", "optional X-Orbit-Dev-Token / client token"),
		configDir: fs.String("config-dir", "", "orbit config directory"),
		dataDir:   fs.String("data-dir", "", "orbit data directory"),
		jsonOut:   fs.Bool("json", false, "output JSON"),
	}
}

func (f busCommonFlags) canUseSocket() (sockPath, delegateToken string, ok bool) {
	if strings.TrimSpace(*f.hubURL) != "" {
		return "", "", false
	}
	return useDelegateSocket("")
}

func (f busCommonFlags) hubClient() *hubClient {
	return newHubClient(*f.configDir, *f.dataDir, *f.hubURL, *f.token)
}

func runBusStatus(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bus status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := registerBusCommonFlags(fs)
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	raw, err := cf.hubClient().doJSON(ctx, http.MethodGet, "/api/v1/bus/status", nil)
	if err != nil {
		return err
	}
	return writeRawJSON(stdout, raw)
}

func runBusPresence(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bus presence", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := registerBusCommonFlags(fs)
	note := fs.String("note", "", "optional owner presence note")
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	if fs.NArg() == 0 && strings.TrimSpace(*note) == "" {
		raw, err := cf.hubClient().doJSON(ctx, http.MethodGet, "/api/v1/bus/presence", nil)
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)
	}
	if fs.NArg() == 0 {
		return errors.New("status is required when setting --note (online|sleeping|away|focus)")
	}
	status := strings.ToLower(strings.TrimSpace(fs.Arg(0)))
	noteVal := strings.TrimSpace(*note)
	if noteVal == "" && fs.NArg() > 1 {
		noteVal = strings.TrimSpace(strings.Join(fs.Args()[1:], " "))
	}
	raw, err := cf.hubClient().doJSON(ctx, http.MethodPut, "/api/v1/bus/presence", map[string]any{
		"status": status,
		"note":   noteVal,
	})
	if err != nil {
		return err
	}
	return writeRawJSON(stdout, raw)
}

type busSayItemsFlag []string

func (f *busSayItemsFlag) String() string { return strings.Join(*f, "\n") }
func (f *busSayItemsFlag) Set(s string) error {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var arr []string
		if err := json.Unmarshal([]byte(trimmed), &arr); err != nil {
			return fmt.Errorf("invalid --item JSON array: %w", err)
		}
		for _, item := range arr {
			if t := strings.TrimSpace(item); t != "" {
				*f = append(*f, t)
			}
		}
		return nil
	}
	*f = append(*f, trimmed)
	return nil
}

func runBusSay(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bus say", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := registerBusCommonFlags(fs)
	to := fs.String("to", "", "target: user, @parent, taskId, or fanout selector (@all|@alls|@proj:<id>|@tag:<tag>)")
	from := fs.String("from", "", "optional sender mailbox (Hub REST mode only)")
	body := fs.String("body", "", "message body (or pass as positional args)")
	var items busSayItemsFlag
	fs.Var(&items, "item", "repeatable or JSON-array Say bubble item (to=user in live session only, max 8 combined)")
	detail := fs.String("detail", "", "optional full-width Detail block (to=user in live session only; pass \"\" with --edit-of to clear)")
	spoken := fs.String("spoken", "", "optional TTS spoken script (to=user in live session only)")
	end := fs.Bool("end", false, "optional concluding-reply hint for --to user inside a session (not required for edit-of or folding trailing output)")
	editOf := fs.String("edit-of", "", "optional event_id (evt_...) of an earlier to=user bus_say bubble in this session to edit in place")
	replyTo := fs.String("reply-to", "", "optional msg_id being replied to")
	priority := fs.String("priority", "", "normal|urgent")
	idem := fs.String("idempotency-key", "", "optional deduplication key")
	wake := fs.Bool("wake", false, "wake idle sessions when using fanout selectors (default false)")
	claimCheck := fs.String("claim-check", "", "optional Claim Check pointer (JSON object or ref/URI string)")
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	hasExplicitDetail := false
	hasExplicitItem := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "detail":
			hasExplicitDetail = true
		case "item":
			hasExplicitItem = true
		}
	})

	msgBody := strings.TrimSpace(*body)
	if msgBody == "" && fs.NArg() > 0 {
		msgBody = strings.TrimSpace(strings.Join(fs.Args(), " "))
	}
	msgDetail := strings.TrimSpace(*detail)
	msgSpoken := strings.TrimSpace(*spoken)
	editOfVal := strings.TrimSpace(*editOf)
	target, _ := protocol.CanonicalBusSayReservedTarget(*to)
	if target == "" {
		return errors.New("--to is required")
	}
	if (hasExplicitDetail || msgDetail != "") && target != "user" {
		return errors.New("--detail requires --to user")
	}
	if msgSpoken != "" && target != "user" {
		return errors.New("--spoken requires --to user")
	}
	if editOfVal != "" && target != "user" {
		return errors.New("--edit-of requires --to user")
	}
	if hasExplicitItem {
		if target != "user" {
			return errors.New("--item requires --to user")
		}
		if editOfVal != "" {
			return errors.New("--item cannot be combined with --edit-of")
		}
		if hasExplicitDetail || msgDetail != "" {
			return errors.New("--item cannot be combined with --detail")
		}
		combinedCount := len(items)
		if msgBody != "" {
			combinedCount++
		}
		if combinedCount > mcpserver.MaxBusSayItems {
			return fmt.Errorf("--item supports at most %d non-empty messages", mcpserver.MaxBusSayItems)
		}
	}
	if target == "user" {
		if msgBody == "" && len(items) == 0 && msgDetail == "" {
			return errors.New("--body, --item, or --detail is required for --to user")
		}
	} else if msgBody == "" {
		return errors.New("--to and --body are required")
	}

	var claimCheckObj map[string]any
	if rawCC := strings.TrimSpace(*claimCheck); rawCC != "" {
		if strings.HasPrefix(rawCC, "{") {
			if err := json.Unmarshal([]byte(rawCC), &claimCheckObj); err != nil {
				return fmt.Errorf("invalid --claim-check JSON: %w", err)
			}
		} else {
			claimCheckObj = map[string]any{"ref": rawCC}
		}
	}

	var raw []byte
	var err error
	if sock, tok, ok := cf.canUseSocket(); ok && strings.TrimSpace(*from) == "" {
		payload := map[string]any{
			"to": target,
		}
		if msgBody != "" {
			payload["body"] = msgBody
		}
		if len(items) > 0 {
			payload["items"] = []string(items)
		}
		if msgDetail != "" {
			payload["detail"] = msgDetail
		} else if editOfVal != "" && hasExplicitDetail {
			payload["detail"] = ""
		}
		if msgSpoken != "" {
			payload["spoken"] = msgSpoken
		}
		if *end {
			if target != "user" {
				return errors.New("--end requires --to user")
			}
			payload["end"] = true
		}
		if editOfVal != "" {
			payload["edit_of"] = editOfVal
		}
		if v := strings.TrimSpace(*replyTo); v != "" {
			payload["reply_to"] = v
		}
		if v := strings.TrimSpace(*priority); v != "" {
			payload["priority"] = v
		}
		if v := strings.TrimSpace(*idem); v != "" {
			payload["idempotency_key"] = v
		}
		if *wake {
			payload["wake"] = true
		}
		if len(claimCheckObj) > 0 {
			payload["claim_check"] = claimCheckObj
		}
		raw, err = mcpserver.NewSocketBackend(sock, tok).CallDelegate(ctx, "bus-say", payload)
	} else if *end {
		return errors.New("--end requires a live session")
	} else if editOfVal != "" {
		return errors.New("--edit-of requires a live session")
	} else if hasExplicitDetail || msgDetail != "" {
		return errors.New("--detail requires a live session")
	} else if msgSpoken != "" {
		return errors.New("--spoken requires a live session")
	} else if hasExplicitItem || len(items) > 0 {
		return errors.New("--item requires a live session")
	} else {
		payload := map[string]any{
			"to":   target,
			"body": msgBody,
		}
		if v := strings.TrimSpace(*from); v != "" {
			payload["from"] = v
		}
		if v := strings.TrimSpace(*replyTo); v != "" {
			payload["reply_to"] = v
		}
		if v := strings.TrimSpace(*priority); v != "" {
			payload["priority"] = v
		}
		if v := strings.TrimSpace(*idem); v != "" {
			payload["idempotency_key"] = v
		}
		if *wake {
			payload["wake"] = true
		}
		if len(claimCheckObj) > 0 {
			payload["claim_check"] = claimCheckObj
		}
		raw, err = cf.hubClient().doJSON(ctx, http.MethodPost, "/api/v1/bus/say", payload)
	}
	if err != nil {
		return err
	}
	return writeRawJSON(stdout, raw)
}

func runBusRead(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bus read", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := registerBusCommonFlags(fs)
	mailbox := fs.String("mailbox", "", "mailbox_id or taskId (Hub REST mode)")
	taskID := fs.String("task", "", "alias for --mailbox")
	msgID := fs.String("msg-id", "", "exact msg_id to retrieve full original body (Claim Check)")
	limit := fs.Int("limit", 20, "max messages")
	includeRead := fs.Bool("include-read", false, "include already-read recent messages")
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	mb := strings.TrimSpace(*mailbox)
	if mb == "" {
		mb = strings.TrimSpace(*taskID)
	}

	var raw []byte
	var err error
	if sock, tok, ok := cf.canUseSocket(); ok && mb == "" {
		payload := map[string]any{
			"limit":        *limit,
			"include_read": *includeRead,
		}
		if v := strings.TrimSpace(*msgID); v != "" {
			payload["msg_id"] = v
		}
		backend := mcpserver.NewSocketBackend(sock, tok)
		payload["defer_ack"] = true
		raw, err = backend.CallDelegate(ctx, "bus-read", payload)
		if err != nil {
			return err
		}
		body, confirm, err := mcpserver.SplitBusRead(raw, backend)
		if err != nil {
			return err
		}
		if err := writeRawJSON(stdout, body); err != nil {
			return err
		}
		if confirm != nil {
			return confirm(ctx)
		}
		return nil
	} else {
		if mb == "" {
			mb = strings.TrimSpace(os.Getenv("ORBIT_TASK_ID"))
		}
		if mb == "" {
			return errors.New("--mailbox (or --task) is required outside an Orbit session")
		}
		payload := map[string]any{
			"mailbox_id":   mb,
			"limit":        *limit,
			"include_read": *includeRead,
		}
		if v := strings.TrimSpace(*msgID); v != "" {
			payload["msg_id"] = v
		}
		raw, err = cf.hubClient().doJSON(ctx, http.MethodPost, "/api/v1/bus/read", payload)
	}
	if err != nil {
		return err
	}
	return writeRawJSON(stdout, raw)
}

func runBusNews(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bus news", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := registerBusCommonFlags(fs)
	mailbox := fs.String("mailbox", "", "mailbox_id or taskId (Hub REST mode)")
	taskID := fs.String("task", "", "alias for --mailbox")
	topic := fs.String("topic", "", "optional topic_id filter")
	limit := fs.Int("limit", 30, "max items")
	peek := fs.Bool("peek", false, "do not advance subscription cursors")
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	mb := strings.TrimSpace(*mailbox)
	if mb == "" {
		mb = strings.TrimSpace(*taskID)
	}

	var raw []byte
	var err error
	if sock, tok, ok := cf.canUseSocket(); ok && mb == "" {
		payload := map[string]any{
			"limit": *limit,
			"peek":  *peek,
		}
		if v := strings.TrimSpace(*topic); v != "" {
			payload["topic_id"] = v
		}
		raw, err = mcpserver.NewSocketBackend(sock, tok).CallDelegate(ctx, "bus-news", payload)
	} else {
		if mb == "" {
			mb = strings.TrimSpace(os.Getenv("ORBIT_TASK_ID"))
		}
		if mb == "" {
			return errors.New("--mailbox (or --task) is required outside an Orbit session")
		}
		payload := map[string]any{
			"mailbox_id": mb,
			"limit":      *limit,
			"peek":       *peek,
		}
		if v := strings.TrimSpace(*topic); v != "" {
			payload["topic_id"] = v
		}
		raw, err = cf.hubClient().doJSON(ctx, http.MethodPost, "/api/v1/bus/news", payload)
	}
	if err != nil {
		return err
	}
	return writeRawJSON(stdout, raw)
}

func runBusSubscribe(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	action := "list"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action = strings.TrimSpace(args[0])
		rest = args[1:]
	}
	action = strings.ToLower(action)
	switch action {
	case "upsert":
		action = "subscribe"
	case "delete":
		action = "unsubscribe"
	case "add-rss":
		action = "add_rss"
	case "add-github":
		action = "add_github"
	case "post-topic":
		action = "post_topic"
	case "cron", "schedule", "timer":
		return runBusSchedule(ctx, append([]string{"create"}, rest...), stdout, stderr)
	case "cancel-cron", "cancel_cron", "cancel-schedule", "cancel_schedule", "cancel":
		return runBusSchedule(ctx, append([]string{"cancel"}, rest...), stdout, stderr)
	}

	fs := flag.NewFlagSet("bus subscribe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := registerBusCommonFlags(fs)
	mailbox := fs.String("mailbox", "", "mailbox_id or taskId (Hub REST mode)")
	taskID := fs.String("task", "", "alias for --mailbox")
	topic := fs.String("topic", "", "topic_id")
	topicKind := fs.String("topic-kind", "", "rss|board|webhook|timer|custom")
	feedURL := fs.String("feed-url", "", "RSS/Atom feed URL (for add_rss)")
	repo := fs.String("repo", "", "GitHub owner/repo (for add_github)")
	var events repeatableStringFlag
	fs.Var(&events, "events", "GitHub events: workflow_runs,pulls,releases (comma-separated or repeatable, for add_github)")
	scheduleID := fs.String("schedule-id", "", "schedule_id to cancel (for unsubscribe)")
	pollSec := fs.Int("poll-interval-sec", 0, "RSS poll interval seconds (>= 60)")
	wakeMode := fs.String("wake-mode", "", "never|match|always")
	wakeFilter := fs.String("wake-filter", "", "keyword or severity:urgent|important")
	title := fs.String("title", "", "title")
	summary := fs.String("summary", "", "summary (for post_topic)")
	eventURL := fs.String("url", "", "optional item URL (for post_topic)")
	severity := fs.String("severity", "", "info|important|urgent (for post_topic)")
	dedupKey := fs.String("dedup-key", "", "dedup_key (for post_topic)")
	includeInactive := fs.Bool("include-inactive", false, "include inactive subscriptions (list in Hub REST mode)")
	if err := parseFlagsPermuted(fs, rest); err != nil {
		return err
	}

	mb := strings.TrimSpace(*mailbox)
	if mb == "" {
		mb = strings.TrimSpace(*taskID)
	}

	if action == "unsubscribe" && strings.TrimSpace(*scheduleID) != "" && strings.TrimSpace(*topic) == "" {
		return cancelBusSchedule(ctx, cf, *scheduleID, mb, stdout)
	}

	payload := map[string]any{
		"action": action,
	}
	if v := strings.TrimSpace(*topic); v != "" {
		payload["topic_id"] = v
	}
	if v := strings.TrimSpace(*topicKind); v != "" {
		payload["topic_kind"] = v
	}
	if v := strings.TrimSpace(*feedURL); v != "" {
		payload["feed_url"] = v
	}
	if v := strings.TrimSpace(*repo); v != "" {
		payload["repo"] = v
	}
	if len(events) > 0 {
		payload["events"] = []string(events)
	}
	if *pollSec > 0 {
		payload["poll_interval_sec"] = *pollSec
	}
	if v := strings.TrimSpace(*wakeMode); v != "" {
		payload["wake_mode"] = v
	}
	if v := strings.TrimSpace(*wakeFilter); v != "" {
		payload["wake_filter"] = v
	}
	if v := strings.TrimSpace(*title); v != "" {
		payload["title"] = v
	}
	if v := strings.TrimSpace(*summary); v != "" {
		payload["summary"] = v
	}
	if v := strings.TrimSpace(*eventURL); v != "" {
		payload["url"] = v
	}
	if v := strings.TrimSpace(*severity); v != "" {
		payload["severity"] = v
	}
	if v := strings.TrimSpace(*dedupKey); v != "" {
		payload["dedup_key"] = v
	}

	var raw []byte
	var err error
	if sock, tok, ok := cf.canUseSocket(); ok && mb == "" {
		raw, err = mcpserver.NewSocketBackend(sock, tok).CallDelegate(ctx, "bus-subscribe", payload)
	} else {
		if mb == "" {
			mb = strings.TrimSpace(os.Getenv("ORBIT_TASK_ID"))
		}
		if mb != "" {
			payload["mailbox_id"] = mb
		}
		if *includeInactive {
			payload["include_inactive"] = true
		}
		raw, err = cf.hubClient().doJSON(ctx, http.MethodPost, "/api/v1/bus/subscribe", payload)
	}
	if err != nil {
		return err
	}
	return writeRawJSON(stdout, raw)
}

func runBusIngest(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bus ingest", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := registerBusCommonFlags(fs)
	topic := fs.String("topic", "", "target topic_id")
	topicKind := fs.String("topic-kind", "", "rss|board|webhook|timer|custom")
	dedupKey := fs.String("dedup-key", "", "topic dedup_key")
	title := fs.String("title", "", "event title")
	summary := fs.String("summary", "", "event summary")
	eventURL := fs.String("event-url", "", "event URL")
	severity := fs.String("severity", "", "info|important|urgent")
	to := fs.String("to", "", "direct target mailbox_id or taskId")
	from := fs.String("from", "webhook", "direct sender label")
	priority := fs.String("priority", "", "normal|urgent")
	body := fs.String("body", "", "direct message body")
	idem := fs.String("idempotency-key", "", "direct message idempotency_key")
	fact := fs.String("fact", "", "optional WakeGate fact to signal after ingest")
	factEvidence := fs.String("fact-evidence", "", "optional evidence string for --fact")
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}

	var raw []byte
	var err error
	if sock, tok, ok := cf.canUseSocket(); ok && strings.TrimSpace(*to) == "" && strings.TrimSpace(*topic) != "" {
		payload := map[string]any{
			"action":   "post_topic",
			"topic_id": strings.TrimSpace(*topic),
		}
		if v := strings.TrimSpace(*topicKind); v != "" {
			payload["topic_kind"] = v
		}
		if v := strings.TrimSpace(*dedupKey); v != "" {
			payload["dedup_key"] = v
		}
		if v := strings.TrimSpace(*title); v != "" {
			payload["title"] = v
		}
		if v := strings.TrimSpace(*summary); v != "" {
			payload["summary"] = v
		}
		if v := strings.TrimSpace(*eventURL); v != "" {
			payload["url"] = v
		}
		if v := strings.TrimSpace(*severity); v != "" {
			payload["severity"] = v
		}
		raw, err = mcpserver.NewSocketBackend(sock, tok).CallDelegate(ctx, "bus-subscribe", payload)
	} else {
		payload := map[string]any{}
		if v := strings.TrimSpace(*topic); v != "" {
			payload["topic_id"] = v
		}
		if v := strings.TrimSpace(*topicKind); v != "" {
			payload["topic_kind"] = v
		}
		if v := strings.TrimSpace(*dedupKey); v != "" {
			payload["dedup_key"] = v
		}
		if v := strings.TrimSpace(*title); v != "" {
			payload["title"] = v
		}
		if v := strings.TrimSpace(*summary); v != "" {
			payload["summary"] = v
		}
		if v := strings.TrimSpace(*eventURL); v != "" {
			payload["url"] = v
		}
		if v := strings.TrimSpace(*severity); v != "" {
			payload["severity"] = v
		}
		if v := strings.TrimSpace(*to); v != "" {
			payload["to_mailbox_id"] = v
			payload["from_mailbox_id"] = strings.TrimSpace(*from)
		}
		if v := strings.TrimSpace(*priority); v != "" {
			payload["priority"] = v
		}
		if v := strings.TrimSpace(*body); v != "" {
			payload["body"] = v
		}
		if v := strings.TrimSpace(*idem); v != "" {
			payload["idempotency_key"] = v
		}
		if v := strings.TrimSpace(*fact); v != "" {
			payload["fact"] = v
		}
		if v := strings.TrimSpace(*factEvidence); v != "" {
			payload["fact_evidence"] = v
		}
		raw, err = cf.hubClient().doJSON(ctx, http.MethodPost, "/api/v1/bus/ingest", payload)
	}
	if err != nil {
		return err
	}
	return writeRawJSON(stdout, raw)
}

func runBusRSS(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	sub := "list"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.TrimSpace(args[0])
		rest = args[1:]
	}

	switch sub {
	case "list":
		fs := flag.NewFlagSet("bus rss list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		enabledOnly := fs.Bool("enabled-only", false, "list only enabled RSS sources")
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		ep := "/api/v1/bus/rss"
		if *enabledOnly {
			ep += "?enabled_only=1"
		}
		raw, err := cf.hubClient().doJSON(ctx, http.MethodGet, ep, nil)
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	case "poll-now", "poll_now":
		fs := flag.NewFlagSet("bus rss poll-now", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		sourceID := fs.String("source-id", "", "optional source_id")
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		raw, err := cf.hubClient().doJSON(ctx, http.MethodPost, "/api/v1/bus/rss", map[string]any{
			"action":    "poll_now",
			"source_id": strings.TrimSpace(*sourceID),
		})
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	case "upsert", "add":
		fs := flag.NewFlagSet("bus rss upsert", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		sourceID := fs.String("source-id", "", "optional source_id")
		feedURL := fs.String("feed-url", "", "RSS 2.0 / Atom 1.0 feed URL")
		title := fs.String("title", "", "optional source title")
		pollSec := fs.Int("poll-interval-sec", 0, "poll interval seconds (>= 60)")
		subscribeMB := fs.String("subscribe", "", "optional mailbox_id or taskId to auto-subscribe")
		wakeMode := fs.String("wake-mode", "", "never|match|always")
		wakeFilter := fs.String("wake-filter", "", "wake_filter for subscribed mailbox")
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*feedURL) == "" {
			return errors.New("--feed-url is required")
		}
		var raw []byte
		var err error
		if sock, tok, ok := cf.canUseSocket(); ok && strings.TrimSpace(*subscribeMB) == "" && strings.TrimSpace(*sourceID) == "" {
			payload := map[string]any{
				"action":   "add_rss",
				"feed_url": strings.TrimSpace(*feedURL),
			}
			if v := strings.TrimSpace(*title); v != "" {
				payload["title"] = v
			}
			if *pollSec > 0 {
				payload["poll_interval_sec"] = *pollSec
			}
			if v := strings.TrimSpace(*wakeMode); v != "" {
				payload["wake_mode"] = v
			}
			if v := strings.TrimSpace(*wakeFilter); v != "" {
				payload["wake_filter"] = v
			}
			raw, err = mcpserver.NewSocketBackend(sock, tok).CallDelegate(ctx, "bus-subscribe", payload)
		} else {
			payload := map[string]any{
				"feed_url": strings.TrimSpace(*feedURL),
			}
			if v := strings.TrimSpace(*sourceID); v != "" {
				payload["source_id"] = v
			}
			if v := strings.TrimSpace(*title); v != "" {
				payload["title"] = v
			}
			if *pollSec > 0 {
				payload["poll_interval_sec"] = *pollSec
			}
			if v := strings.TrimSpace(*subscribeMB); v != "" {
				payload["subscribe_mailbox_id"] = v
			}
			if v := strings.TrimSpace(*wakeMode); v != "" {
				payload["wake_mode"] = v
			}
			if v := strings.TrimSpace(*wakeFilter); v != "" {
				payload["wake_filter"] = v
			}
			raw, err = cf.hubClient().doJSON(ctx, http.MethodPost, "/api/v1/bus/rss", payload)
		}
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	default:
		return fmt.Errorf("unknown rss subcommand %q (expected upsert|list|poll-now)", sub)
	}
}

func runBusGitHub(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	sub := "list"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		rest = args[1:]
	}

	switch sub {
	case "list":
		fs := flag.NewFlagSet("bus github list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		raw, err := cf.hubClient().doJSON(ctx, http.MethodGet, "/api/v1/bus/github", nil)
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	case "upsert", "add":
		fs := flag.NewFlagSet("bus github upsert", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		sourceID := fs.String("source", "", "optional source_id (defaults to owner-repo)")
		repo := fs.String("repo", "", "GitHub repository in owner/repo format")
		var events repeatableStringFlag
		fs.Var(&events, "events", "GitHub events: workflow_runs,pulls,releases (comma-separated or repeatable)")
		branchFilter := fs.String("branch-filter", "", "optional branch filter for workflow_runs")
		workflowFilter := fs.String("workflow-filter", "", "optional workflow name/path filter for workflow_runs")
		mode := fs.String("mode", "inbox", "inbox | immediate")
		topic := fs.String("topic", "", "topic_id for mode=inbox (default github:<owner>/<repo>)")
		target := fs.String("target", "", "target_mailbox (required for mode=immediate; supports task:<id> or spawn:<projectId>)")
		factTmpl := fs.String("fact-template", "", "optional WakeGate fact template")
		pollSec := fs.Int("poll-interval-sec", 0, "ETag poll interval seconds (>= 15, default 30)")
		disabled := fs.Bool("disabled", false, "create/update GitHub source in disabled state")
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*repo) == "" {
			return errors.New("--repo is required")
		}
		enabled := !*disabled
		payload := map[string]any{
			"action":  "upsert",
			"repo":    strings.TrimSpace(*repo),
			"mode":    strings.TrimSpace(*mode),
			"enabled": enabled,
		}
		if v := strings.TrimSpace(*sourceID); v != "" {
			payload["source_id"] = v
		}
		if len(events) > 0 {
			payload["events"] = []string(events)
		}
		if v := strings.TrimSpace(*branchFilter); v != "" {
			payload["branch_filter"] = v
		}
		if v := strings.TrimSpace(*workflowFilter); v != "" {
			payload["workflow_filter"] = v
		}
		if v := strings.TrimSpace(*topic); v != "" {
			payload["topic_id"] = v
		}
		if v := strings.TrimSpace(*target); v != "" {
			payload["target_mailbox"] = v
		}
		if v := strings.TrimSpace(*factTmpl); v != "" {
			payload["fact_template"] = v
		}
		if *pollSec > 0 {
			payload["poll_interval_sec"] = *pollSec
		}
		raw, err := cf.hubClient().doJSON(ctx, http.MethodPost, "/api/v1/bus/github", payload)
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	case "poll-now", "poll_now":
		fs := flag.NewFlagSet("bus github poll-now", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		sourceID := fs.String("source", "", "GitHub source_id")
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		sid := strings.TrimSpace(*sourceID)
		if sid == "" && fs.NArg() > 0 {
			sid = strings.TrimSpace(fs.Arg(0))
		}
		if sid == "" {
			return errors.New("--source <sourceId> is required")
		}
		raw, err := cf.hubClient().doJSON(ctx, http.MethodPost, "/api/v1/bus/github", map[string]any{
			"action":    "poll_now",
			"source_id": sid,
		})
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	case "delete", "rm":
		fs := flag.NewFlagSet("bus github delete", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		sourceID := fs.String("source", "", "GitHub source_id")
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		sid := strings.TrimSpace(*sourceID)
		if sid == "" && fs.NArg() > 0 {
			sid = strings.TrimSpace(fs.Arg(0))
		}
		if sid == "" {
			return errors.New("--source <sourceId> is required")
		}
		raw, err := cf.hubClient().doJSON(ctx, http.MethodDelete, "/api/v1/bus/github/"+url.PathEscape(sid), nil)
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	default:
		return fmt.Errorf("unknown github subcommand %q (expected list|upsert|poll-now|delete)", sub)
	}
}

func runBusSchedule(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	sub := "list"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.TrimSpace(args[0])
		rest = args[1:]
	}

	switch sub {
	case "list":
		fs := flag.NewFlagSet("bus schedule list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		owner := fs.String("owner", "", "filter owner_mailbox_id or taskId")
		targetID := fs.String("target-id", "", "filter target_id")
		state := fs.String("state", "active", "active|completed|cancelled|all")
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		var raw []byte
		var err error
		if sock, tok, ok := cf.canUseSocket(); ok && strings.TrimSpace(*owner) == "" && strings.TrimSpace(*targetID) == "" && strings.TrimSpace(*state) == "active" {
			raw, err = mcpserver.NewSocketBackend(sock, tok).CallDelegate(ctx, "bus-schedule", map[string]any{
				"action": "list",
			})
		} else {
			q := url.Values{}
			if v := strings.TrimSpace(*owner); v != "" {
				q.Set("owner_mailbox_id", v)
			}
			if v := strings.TrimSpace(*targetID); v != "" {
				q.Set("target_id", v)
			}
			if v := strings.TrimSpace(*state); v != "" {
				q.Set("state", v)
			}
			ep := "/api/v1/bus/schedule"
			if enc := q.Encode(); enc != "" {
				ep += "?" + enc
			}
			raw, err = cf.hubClient().doJSON(ctx, http.MethodGet, ep, nil)
		}
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	case "create":
		fs := flag.NewFlagSet("bus schedule create", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		owner := fs.String("owner", "", "owner mailbox_id or taskId (Hub REST mode)")
		targetKind := fs.String("target-kind", "direct", "direct|topic")
		targetID := fs.String("target-id", "", "target mailbox_id, taskId, @parent, or topic_id")
		ruleKind := fs.String("rule-kind", "", "once|interval|cron (auto-inferred if omitted)")
		delaySec := fs.Int("delay-sec", -1, "delay seconds (for once)")
		runAt := fs.String("run-at", "", "RFC3339 timestamp (for once)")
		intervalSec := fs.Int("interval-sec", 0, "repeat seconds (for interval)")
		cronExpr := fs.String("cron", "", "5-field cron expression")
		cronExprAlt := fs.String("cron-expr", "", "alias for --cron")
		tz := fs.String("timezone", "UTC", "IANA timezone")
		priority := fs.String("priority", "", "normal|urgent")
		title := fs.String("title", "", "reminder title")
		body := fs.String("body", "", "reminder body")
		metaStr := fs.String("meta", "", "optional JSON metadata object (e.g. spawn config)")
		maxRuns := fs.Int("max-runs", 0, "max executions (0 = unlimited for recurring)")
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		effectiveCron := strings.TrimSpace(*cronExpr)
		if effectiveCron == "" {
			effectiveCron = strings.TrimSpace(*cronExprAlt)
		}
		rk := strings.TrimSpace(*ruleKind)
		if rk == "" {
			switch {
			case effectiveCron != "":
				rk = "cron"
			case *intervalSec > 0:
				rk = "interval"
			default:
				rk = "once"
			}
		}
		payload := map[string]any{
			"action":      "create",
			"target_kind": strings.TrimSpace(*targetKind),
			"rule_kind":   rk,
			"timezone":    strings.TrimSpace(*tz),
		}
		if v := strings.TrimSpace(*targetID); v != "" {
			payload["target_id"] = v
		}
		if *delaySec >= 0 {
			payload["delay_sec"] = *delaySec
		}
		if v := strings.TrimSpace(*runAt); v != "" {
			payload["run_at"] = v
		}
		if *intervalSec > 0 {
			payload["interval_sec"] = *intervalSec
		}
		if effectiveCron != "" {
			payload["cron_expr"] = effectiveCron
		}
		if v := strings.TrimSpace(*priority); v != "" {
			payload["priority"] = v
		}
		if v := strings.TrimSpace(*title); v != "" {
			payload["title"] = v
		}
		if v := strings.TrimSpace(*body); v != "" {
			payload["body"] = v
		}
		if v := strings.TrimSpace(*metaStr); v != "" {
			var metaObj map[string]any
			if err := json.Unmarshal([]byte(v), &metaObj); err != nil {
				return fmt.Errorf("invalid --meta JSON: %w", err)
			}
			payload["meta"] = metaObj
		}
		if *maxRuns > 0 {
			payload["max_runs"] = *maxRuns
		}
		var raw []byte
		var err error
		if sock, tok, ok := cf.canUseSocket(); ok && strings.TrimSpace(*owner) == "" {
			raw, err = mcpserver.NewSocketBackend(sock, tok).CallDelegate(ctx, "bus-schedule", payload)
		} else {
			if v := strings.TrimSpace(*owner); v != "" {
				payload["owner_mailbox_id"] = v
			} else if envTask := strings.TrimSpace(os.Getenv("ORBIT_TASK_ID")); envTask != "" {
				payload["owner_mailbox_id"] = envTask
			}
			raw, err = cf.hubClient().doJSON(ctx, http.MethodPost, "/api/v1/bus/schedule", payload)
		}
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	case "cancel":
		fs := flag.NewFlagSet("bus schedule cancel", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		id := fs.String("id", "", "schedule_id")
		scheduleIDFlag := fs.String("schedule-id", "", "alias for --id")
		owner := fs.String("owner", "", "optional owner_mailbox_id")
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		schedID := strings.TrimSpace(*id)
		if schedID == "" {
			schedID = strings.TrimSpace(*scheduleIDFlag)
		}
		if schedID == "" && fs.NArg() > 0 {
			schedID = strings.TrimSpace(fs.Arg(0))
		}
		return cancelBusSchedule(ctx, cf, schedID, *owner, stdout)

	default:
		return fmt.Errorf("unknown schedule subcommand %q (expected create|list|cancel)", sub)
	}
}

func cancelBusSchedule(ctx context.Context, cf busCommonFlags, schedID, owner string, stdout io.Writer) error {
	schedID = strings.TrimSpace(schedID)
	if schedID == "" {
		return errors.New("--id <scheduleId> is required")
	}
	owner = strings.TrimSpace(owner)
	var raw []byte
	var err error
	if sock, tok, ok := cf.canUseSocket(); ok && owner == "" {
		raw, err = mcpserver.NewSocketBackend(sock, tok).CallDelegate(ctx, "bus-schedule", map[string]any{
			"action":      "cancel",
			"schedule_id": schedID,
		})
	} else {
		payload := map[string]any{
			"action":      "cancel",
			"schedule_id": schedID,
		}
		if owner != "" {
			payload["owner_mailbox_id"] = owner
		}
		raw, err = cf.hubClient().doJSON(ctx, http.MethodPost, "/api/v1/bus/schedule", payload)
	}
	if err != nil {
		return err
	}
	return writeRawJSON(stdout, raw)
}

func runBusGate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	sub := "list"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.TrimSpace(args[0])
		rest = args[1:]
	}

	switch sub {
	case "list":
		fs := flag.NewFlagSet("bus gate list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		state := fs.String("state", "", "armed|triggered|cancelled|all")
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		ep := "/api/v1/bus/gates"
		if v := strings.TrimSpace(*state); v != "" {
			ep += "?state=" + url.QueryEscape(v)
		}
		raw, err := cf.hubClient().doJSON(ctx, http.MethodGet, ep, nil)
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	case "create":
		fs := flag.NewFlagSet("bus gate create", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		target := fs.String("target", "", "target mailbox (task:<id>, tsk_..., or spawn:<projectId>)")
		title := fs.String("title", "", "gate title")
		prompt := fs.String("prompt", "", "wake prompt delivered when gate unlocks")
		metaStr := fs.String("meta", "", "optional JSON metadata object")
		var facts repeatableStringFlag
		var notDuring repeatableStringFlag
		fs.Var(&facts, "fact", "required fact (repeatable or comma-separated)")
		fs.Var(&notDuring, "not-during", "blocked owner presence statuses (repeatable or comma-separated, e.g. sleeping,away)")
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*target) == "" || strings.TrimSpace(*prompt) == "" || len(facts) == 0 {
			return errors.New("--target, --prompt, and at least one --fact are required")
		}
		payload := map[string]any{
			"target_mailbox":      strings.TrimSpace(*target),
			"title":               strings.TrimSpace(*title),
			"required_facts":      []string(facts),
			"not_during_presence": []string(notDuring),
			"wake_prompt":         strings.TrimSpace(*prompt),
		}
		if v := strings.TrimSpace(*metaStr); v != "" {
			var metaObj map[string]any
			if err := json.Unmarshal([]byte(v), &metaObj); err != nil {
				return fmt.Errorf("invalid --meta JSON: %w", err)
			}
			payload["meta"] = metaObj
		}
		raw, err := cf.hubClient().doJSON(ctx, http.MethodPost, "/api/v1/bus/gates", payload)
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	case "signal":
		fs := flag.NewFlagSet("bus gate signal", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		fact := fs.String("fact", "", "fact identifier to satisfy")
		evidence := fs.String("evidence", "", "optional evidence summary")
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		f := strings.TrimSpace(*fact)
		if f == "" && fs.NArg() > 0 {
			f = strings.TrimSpace(fs.Arg(0))
		}
		if f == "" {
			return errors.New("--fact is required")
		}
		raw, err := cf.hubClient().doJSON(ctx, http.MethodPost, "/api/v1/bus/gates/signal", map[string]any{
			"fact":     f,
			"evidence": strings.TrimSpace(*evidence),
		})
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	case "cancel":
		fs := flag.NewFlagSet("bus gate cancel", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		id := fs.String("id", "", "gate_id")
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		gid := strings.TrimSpace(*id)
		if gid == "" && fs.NArg() > 0 {
			gid = strings.TrimSpace(fs.Arg(0))
		}
		if gid == "" {
			return errors.New("--id <gateId> is required")
		}
		raw, err := cf.hubClient().doJSON(ctx, http.MethodDelete, "/api/v1/bus/gates/"+url.PathEscape(gid), nil)
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	default:
		return fmt.Errorf("unknown gate subcommand %q (expected create|list|signal|cancel)", sub)
	}
}

func runBusWebhook(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	sub := "list"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.TrimSpace(args[0])
		rest = args[1:]
	}

	switch sub {
	case "list":
		fs := flag.NewFlagSet("bus webhook list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		raw, err := cf.hubClient().doJSON(ctx, http.MethodGet, "/api/v1/bus/webhooks", nil)
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	case "upsert", "add":
		fs := flag.NewFlagSet("bus webhook upsert", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		sourceID := fs.String("source", "", "webhook source_id (URL path /api/hooks/<source>)")
		secret := fs.String("secret", "", "HMAC-SHA256 shared secret")
		mode := fs.String("mode", "inbox", "inbox | immediate")
		target := fs.String("target", "", "target_mailbox (required for mode=immediate; supports task:<id> or spawn:<projectId>)")
		topic := fs.String("topic", "", "topic_id for mode=inbox (default webhook:<source>)")
		factTmpl := fs.String("fact-template", "", "optional WakeGate fact template (supports {{source}}, {{event}}, {{action}}, {{status}}, {{fact}})")
		disabled := fs.Bool("disabled", false, "create/update webhook source in disabled state")
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*sourceID) == "" {
			return errors.New("--source is required")
		}
		enabled := !*disabled
		payload := map[string]any{
			"source_id":      strings.TrimSpace(*sourceID),
			"secret_hmac":    strings.TrimSpace(*secret),
			"mode":           strings.TrimSpace(*mode),
			"target_mailbox": strings.TrimSpace(*target),
			"topic_id":       strings.TrimSpace(*topic),
			"fact_template":  strings.TrimSpace(*factTmpl),
			"enabled":        enabled,
		}
		raw, err := cf.hubClient().doJSON(ctx, http.MethodPost, "/api/v1/bus/webhooks", payload)
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	case "delete", "rm":
		fs := flag.NewFlagSet("bus webhook delete", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := registerBusCommonFlags(fs)
		sourceID := fs.String("source", "", "webhook source_id")
		if err := parseFlagsPermuted(fs, rest); err != nil {
			return err
		}
		sid := strings.TrimSpace(*sourceID)
		if sid == "" && fs.NArg() > 0 {
			sid = strings.TrimSpace(fs.Arg(0))
		}
		if sid == "" {
			return errors.New("--source <sourceId> is required")
		}
		raw, err := cf.hubClient().doJSON(ctx, http.MethodDelete, "/api/v1/bus/webhooks/"+url.PathEscape(sid), nil)
		if err != nil {
			return err
		}
		return writeRawJSON(stdout, raw)

	default:
		return fmt.Errorf("unknown webhook subcommand %q (expected upsert|list|delete)", sub)
	}
}

// runBusHookCheck implements the <=150ms strict fail-open unread probe via Runner Socket.
// Contract: on missing env, transport error, timeout, no unread, or cooldown -> writes 0 bytes to stdout and returns nil (exit 0).
func runBusHookCheck(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bus hook-check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format: text or claude-hook")
	peek := fs.Bool("peek", false, "do not update remind cooldown")
	timeout := fs.Duration("timeout", busHookDefaultTimeout, "hard fail-open timeout (clamped <=150ms)")
	if err := parseFlagsPermuted(fs, args); err != nil {
		return nil
	}

	sock := strings.TrimSpace(os.Getenv("ORBIT_RUNNER_SOCK"))
	if sock == "" || sock == "none" {
		return nil
	}
	tok := strings.TrimSpace(os.Getenv("ORBIT_DELEGATE_TOKEN"))

	effTimeout := *timeout
	if effTimeout <= 0 || effTimeout > busHookMaxTimeout {
		effTimeout = busHookMaxTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, effTimeout)
	defer cancel()

	payload := map[string]any{
		"peek": *peek,
	}
	if tok == "" {
		if cwd, err := os.Getwd(); err == nil && strings.TrimSpace(cwd) != "" {
			payload["cwd"] = cwd
		}
		if tid := strings.TrimSpace(os.Getenv("ORBIT_TASK_ID")); tid != "" {
			payload["taskId"] = tid
		}
	}

	backend := mcpserver.NewSocketBackend(sock, tok)
	backend.HTTPClient.Timeout = effTimeout
	raw, err := backend.CallDelegate(probeCtx, "bus-hook-check", payload)
	if err != nil {
		return nil
	}

	var checkResp struct {
		ShouldRemind bool   `json:"should_remind"`
		Reminder     string `json:"reminder"`
	}
	if err := json.Unmarshal(raw, &checkResp); err != nil {
		return nil
	}
	reminder := strings.TrimSpace(checkResp.Reminder)
	if !checkResp.ShouldRemind || reminder == "" {
		return nil
	}

	if strings.EqualFold(strings.TrimSpace(*format), "claude-hook") {
		out, err := json.Marshal(map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     "PostToolUse",
				"additionalContext": reminder,
			},
		})
		if err != nil {
			return nil
		}
		_, _ = stdout.Write(append(out, '\n'))
		return nil
	}
	_, _ = fmt.Fprintln(stdout, reminder)
	return nil
}

// queryRunnerWhoami performs a <=150ms strict fail-open tokenless POST /delegate/whoami
// against ORBIT_RUNNER_SOCK. Returns (resp, true) only when HTTP 200 and resp.Matched is true.
func queryRunnerWhoami(ctx context.Context, sockPath, cwd, taskID string, timeout time.Duration) (runner.LocalWhoamiResponse, bool) {
	sock := strings.TrimSpace(sockPath)
	if sock == "" || sock == "none" {
		return runner.LocalWhoamiResponse{}, false
	}
	if timeout <= 0 || timeout > busHookMaxTimeout {
		timeout = busHookMaxTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	payload := map[string]any{}
	if c := strings.TrimSpace(cwd); c != "" {
		payload["cwd"] = c
	}
	if tid := strings.TrimSpace(taskID); tid != "" {
		payload["task_id"] = tid
	}
	backend := mcpserver.NewSocketBackend(sock, "")
	backend.HTTPClient.Timeout = timeout
	raw, err := backend.CallDelegate(probeCtx, "whoami", payload)
	if err != nil {
		return runner.LocalWhoamiResponse{}, false
	}
	var out runner.LocalWhoamiResponse
	if err := json.Unmarshal(raw, &out); err != nil || !out.Matched {
		return runner.LocalWhoamiResponse{}, false
	}
	return out, true
}

func agyPreToolUseRedirectReason(toolName string) string {
	switch strings.TrimSpace(toolName) {
	case "invoke_subagent", "define_subagent", "swarm":
		return "In an active Orbit session, use Orbit's orbit_spawn_child MCP tool (and orbit_list_children / orbit_read_child / orbit_send_child) instead of hidden host subagent/swarm tools so child sessions stay observable in Orbit."
	case "schedule":
		return `In an active Orbit session, use Orbit's bus_subscribe MCP tool instead of the host schedule tool: prefer event wakeups (webhook:<source>, add_rss, or github:<owner>/<repo> with wake_mode="match"|"always") for external status/CI/PR/releases, and use action="cron" (alias bus_schedule) only for pure wall-clock schedules.`
	default:
		return ""
	}
}

// runBusAgyHook implements the <=150ms strict fail-open AGY PreInvocation/PreToolUse/Stop command hook.
// PreToolUse redirects hidden host subagent/timer tools to Orbit MCP tools strictly when /delegate/whoami
// matches a unique active attempt for cwd. PreInvocation/Stop perform single-stage atomic drain against
// Runner (/in-turn/agy-drain -> Hub SQLite + busd). Any error, non-match, or timeout outputs "{}\n".
func runBusAgyHook(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	writeNoop := func() error {
		_, _ = stdout.Write([]byte("{}\n"))
		return nil
	}
	fs := flag.NewFlagSet("bus agy-hook", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	timeout := fs.Duration("timeout", busHookDefaultTimeout, "hard fail-open timeout (clamped <=150ms)")
	if err := parseFlagsPermuted(fs, args); err != nil {
		return writeNoop()
	}

	sock := strings.TrimSpace(os.Getenv("ORBIT_RUNNER_SOCK"))
	if sock == "" || sock == "none" {
		return writeNoop()
	}

	effTimeout := *timeout
	if effTimeout <= 0 || effTimeout > busHookMaxTimeout {
		effTimeout = busHookMaxTimeout
	}
	hookCtx, cancel := context.WithTimeout(ctx, effTimeout)
	defer cancel()

	var hookIn struct {
		HookEventName     string `json:"hookEventName"`
		ConversationID    string `json:"conversationId"`
		CWD               string `json:"cwd"`
		InvocationNum     int    `json:"invocationNum"`
		TerminationReason string `json:"terminationReason"`
		Error             string `json:"error"`
		ToolCall          *struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"toolCall"`
	}
	if stdin != nil {
		type readRes struct {
			data []byte
			err  error
		}
		ch := make(chan readRes, 1)
		go func() {
			data, err := io.ReadAll(io.LimitReader(stdin, 256<<10))
			ch <- readRes{data: data, err: err}
		}()
		select {
		case res := <-ch:
			if res.err != nil || len(bytes.TrimSpace(res.data)) == 0 || json.Unmarshal(res.data, &hookIn) != nil {
				return writeNoop()
			}
		case <-hookCtx.Done():
			return writeNoop()
		}
	}

	eventName := strings.TrimSpace(hookIn.HookEventName)
	switch eventName {
	case "PreToolUse":
		toolName := ""
		if hookIn.ToolCall != nil {
			toolName = strings.TrimSpace(hookIn.ToolCall.Name)
		}
		reason := agyPreToolUseRedirectReason(toolName)
		if reason == "" {
			return writeNoop()
		}
		cwd := strings.TrimSpace(hookIn.CWD)
		if cwd == "" {
			if wd, err := os.Getwd(); err == nil {
				cwd = strings.TrimSpace(wd)
			}
		}
		if _, ok := queryRunnerWhoami(hookCtx, sock, cwd, "", effTimeout); !ok {
			return writeNoop()
		}
		out, err := json.Marshal(struct {
			Decision string `json:"decision"`
			Reason   string `json:"reason"`
		}{
			Decision: "deny",
			Reason:   reason,
		})
		if err != nil {
			return writeNoop()
		}
		_, _ = stdout.Write(append(out, '\n'))
		return nil
	case "PreInvocation":
		if hookIn.InvocationNum < 1 {
			return writeNoop()
		}
	case "Stop":
		if strings.TrimSpace(hookIn.TerminationReason) != "NO_TOOL_CALL" || strings.TrimSpace(hookIn.Error) != "" {
			return writeNoop()
		}
	default:
		return writeNoop()
	}

	cwd := strings.TrimSpace(hookIn.CWD)
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = strings.TrimSpace(wd)
		}
	}
	reqBody, err := json.Marshal(runner.AgyHookDrainRequest{
		HookEventName:     eventName,
		ConversationID:    strings.TrimSpace(hookIn.ConversationID),
		CWD:               cwd,
		TaskID:            strings.TrimSpace(os.Getenv("ORBIT_TASK_ID")),
		InvocationNum:     hookIn.InvocationNum,
		TerminationReason: strings.TrimSpace(hookIn.TerminationReason),
		Error:             strings.TrimSpace(hookIn.Error),
	})
	if err != nil {
		return writeNoop()
	}

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(dctx, "unix", sock)
			},
		},
	}
	req, err := http.NewRequestWithContext(hookCtx, http.MethodPost, "http://orbit-runner/in-turn/agy-drain", bytes.NewReader(reqBody))
	if err != nil {
		return writeNoop()
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return writeNoop()
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return writeNoop()
	}

	var drainResp runner.AgyHookDrainResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&drainResp); err != nil || len(drainResp.Items) == 0 {
		return writeNoop()
	}
	texts := make([]string, 0, len(drainResp.Items))
	for _, it := range drainResp.Items {
		if t := strings.TrimSpace(it.Body); t != "" {
			texts = append(texts, t)
		}
	}
	if len(texts) == 0 {
		return writeNoop()
	}

	var out []byte
	if eventName == "PreInvocation" {
		type userMsgStep struct {
			UserMessage string `json:"userMessage"`
		}
		steps := make([]userMsgStep, 0, len(texts))
		for _, t := range texts {
			steps = append(steps, userMsgStep{UserMessage: t})
		}
		out, err = json.Marshal(struct {
			InjectSteps []userMsgStep `json:"injectSteps"`
		}{InjectSteps: steps})
	} else {
		out, err = json.Marshal(struct {
			Decision string `json:"decision"`
			Reason   string `json:"reason"`
		}{Decision: "continue", Reason: strings.Join(texts, "\n\n")})
	}
	if err != nil {
		return writeNoop()
	}
	_, _ = stdout.Write(append(out, '\n'))
	return nil
}
