package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/client"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/hook"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/mcp"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/server"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/store"
)

// Version metadata injected via -ldflags at build time.
var (
	Version   = "0.1.0-dev"
	Commit    = "none"
	BuildDate = "unknown"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}

	sub := os.Args[1]
	args := os.Args[2:]

	var err error
	switch sub {
	case "up":
		err = cmdUp(args)
	case "mcp-serve":
		err = cmdMCPServe(args)
	case "hook-check":
		cmdHookCheck(args)
		return
	case "healthz":
		err = cmdHealthz(args)
	case "mailbox":
		err = cmdMailbox(args)
	case "presence":
		err = cmdPresence(args)
	case "say":
		err = cmdSay(args)
	case "read":
		err = cmdRead(args)
	case "news":
		err = cmdNews(args)
	case "subscribe":
		err = cmdSubscribe(args)
	case "ingest":
		err = cmdIngest(args)
	case "rss":
		err = cmdRSS(args)
	case "schedule":
		err = cmdSchedule(args)
	case "wake":
		err = cmdWake(args)
	case "version", "-version", "--version":
		fmt.Printf("h8o-busd %s (commit=%s built=%s)\n", Version, Commit, BuildDate)
		return
	case "help", "-h", "--help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", sub)
		printUsage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "h8o-busd %s: %v\n", sub, err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`h8o-busd — Asynchronous session mailbox & event wakeup daemon

Usage:
  h8o-busd <command> [flags]

Daemon & Agent Commands:
  up          Start the busd daemon (Unix socket and/or authenticated HTTP)
  mcp-serve   Run the strict 5-tool stdio MCP server bound to ORBIT_BUS_MAILBOX
  hook-check  Run the <1ms fail-open unread probe (--format text|claude-hook)
  healthz     Probe daemon SQLite RW/RO health

Client Commands:
  mailbox     upsert | list
  presence    Update mailbox presence (idle|running|detached)
  say         Send a direct message to a mailbox or "user"
  read        Read direct messages for a mailbox
  news        Pull incremental subscribed feed items
  subscribe   upsert | delete | list
  ingest      Ingest an external topic or direct event
  rss         upsert | list | poll-now
  schedule    create | list | cancel
  wake        claim | list | ack | nack
  version     Print build version metadata
`)
}

func resolveCanonicalExecutable() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		return resolved
	}
	return exe
}

func cmdUp(args []string) error {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	defaultSock := ""
	if server.SupportsUnixSocket() {
		defaultSock = client.DefaultSocketPath()
	}
	dbPath := fs.String("db", client.DefaultDBPath(), "SQLite WAL database path")
	sockPath := fs.String("socket", defaultSock, "Unix domain socket path (empty disables Unix socket)")
	sockToken := fs.String("socket-token", "", "optional Bearer token required on Unix socket")
	httpListen := fs.String("http-listen", "", "optional TCP HTTP listen address (e.g. 127.0.0.1:4320)")
	httpToken := fs.String("http-token", strings.TrimSpace(os.Getenv(client.EnvBusToken)), "Bearer token required for TCP HTTP listener")
	parentPID := fs.Int("parent-pid", 0, "optional parent PID to monitor; gracefully exit when gone (0 disables)")
	instanceID := fs.String("instance-id", "", "optional unique instance identifier reported on /v1/healthz")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *parentPID < 0 {
		return fmt.Errorf("invalid --parent-pid %d", *parentPID)
	}

	// Resolve canonical executable path once at startup (fleet-update contract).
	origExe := resolveCanonicalExecutable()

	expDB := client.ExpandPath(*dbPath)
	expSock := client.ExpandPath(*sockPath)
	if expSock == "" && strings.TrimSpace(*httpListen) == "" {
		return errors.New("specify --socket (Unix) and/or --http-listen with --http-token")
	}

	sigCtx, stop := notifyShutdownContext(context.Background())
	defer stop()
	ctx, cancel := context.WithCancel(sigCtx)
	defer cancel()

	st, err := store.Open(ctx, expDB)
	if err != nil {
		return fmt.Errorf("open store %s: %w", expDB, err)
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			log.Printf("h8o-busd: close store error: %v", cerr)
		}
	}()

	srv := server.New(server.Options{
		Store:       st,
		SocketPath:  expSock,
		SocketToken: strings.TrimSpace(*sockToken),
		HTTPListen:  strings.TrimSpace(*httpListen),
		HTTPToken:   strings.TrimSpace(*httpToken),
		InstanceID:  strings.TrimSpace(*instanceID),
	})
	if err := srv.Start(ctx); err != nil {
		return err
	}

	if *parentPID > 0 {
		startParentWatchdog(ctx, *parentPID, 2*time.Second, func() {
			log.Printf("h8o-busd: parent pid %d no longer alive; shutting down", *parentPID)
			cancel()
		})
	}

	log.Printf("h8o-busd %s started (exe=%s db=%s socket=%q http=%q parent_pid=%d instance_id=%q)", Version, origExe, st.Path(), srv.SocketPath(), srv.TCPAddr(), *parentPID, strings.TrimSpace(*instanceID))

	<-ctx.Done()
	log.Printf("h8o-busd shutting down...")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	return nil
}

func cmdMCPServe(args []string) error {
	fs := flag.NewFlagSet("mcp-serve", flag.ContinueOnError)
	sock := fs.String("socket", "", "busd Unix socket path (overrides ORBIT_BUS_SOCK)")
	urlFlag := fs.String("url", "", "busd HTTP base URL (overrides ORBIT_BUS_URL)")
	token := fs.String("token", "", "Bearer token (overrides ORBIT_BUS_TOKEN)")
	mailbox := fs.String("mailbox", strings.TrimSpace(os.Getenv(client.EnvBusMailbox)), "bound caller mailbox_id (overrides ORBIT_BUS_MAILBOX)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg := client.ResolveConfigFromEnv(*sock, *urlFlag, *token, 30*time.Second)
	cli := client.New(cfg)
	srv, err := mcp.New(cli, *mailbox, os.Stderr)
	if err != nil {
		return err
	}

	ctx, stop := notifyShutdownContext(context.Background())
	defer stop()
	return srv.ServeStdio(ctx, os.Stdin, os.Stdout)
}

func cmdHookCheck(args []string) {
	fs := flag.NewFlagSet("hook-check", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	format := fs.String("format", hook.FormatText, "output format: text or claude-hook")
	mailbox := fs.String("mailbox", strings.TrimSpace(os.Getenv(client.EnvBusMailbox)), "mailbox_id (default ORBIT_BUS_MAILBOX)")
	sock := fs.String("socket", "", "busd Unix socket path")
	urlFlag := fs.String("url", "", "busd HTTP base URL")
	token := fs.String("token", "", "Bearer token")
	timeout := fs.Duration("timeout", hook.DefaultTimeout, "hard fail-open timeout (clamped to <=150ms)")
	if err := fs.Parse(args); err != nil {
		// Fail-open even on flag issues? Keep 0 stdout and exit 0 for hook resilience.
		return
	}

	cfg := client.ResolveConfigFromEnv(*sock, *urlFlag, *token, *timeout)
	hook.Check(context.Background(), hook.Options{
		ClientCfg: cfg,
		MailboxID: *mailbox,
		Format:    *format,
		Timeout:   *timeout,
	}, os.Stdout)
}

// --- Shared Client CLI Flags ---

type connFlags struct {
	sock  *string
	url   *string
	token *string
}

func registerConnFlags(fs *flag.FlagSet) connFlags {
	return connFlags{
		sock:  fs.String("socket", "", "busd Unix socket path"),
		url:   fs.String("url", "", "busd HTTP base URL"),
		token: fs.String("token", "", "Bearer token"),
	}
}

func (f connFlags) client(timeout time.Duration) *client.Client {
	return client.New(client.ResolveConfigFromEnv(*f.sock, *f.url, *f.token, timeout))
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func cmdHealthz(args []string) error {
	fs := flag.NewFlagSet("healthz", flag.ContinueOnError)
	cf := registerConnFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	resp, err := cf.client(5 * time.Second).Healthz(context.Background())
	if err != nil {
		return err
	}
	return printJSON(resp)
}

func cmdMailbox(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: h8o-busd mailbox <upsert|list> [flags]")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "upsert":
		fs := flag.NewFlagSet("mailbox upsert", flag.ContinueOnError)
		cf := registerConnFlags(fs)
		id := fs.String("id", strings.TrimSpace(os.Getenv(client.EnvBusMailbox)), "mailbox_id")
		title := fs.String("title", "", "mailbox title")
		hostKind := fs.String("host-kind", "", "orbit|hebi8|standalone")
		hostID := fs.String("host-id", "", "host_id")
		machineID := fs.String("machine-id", "", "machine_id")
		presence := fs.String("presence", "", "idle|running|detached")
		lifecycle := fs.String("lifecycle", "", "active|archived|cancelled")
		wakePolicy := fs.String("wake-policy", "", "auto|urgent_only|passive")
		debounceMs := fs.Int64("debounce-ms", -1, "sliding debounce window in ms")
		cooldownMs := fs.Int64("remind-cooldown-ms", -1, "hook remind cooldown in ms")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		req := model.UpsertMailboxRequest{MailboxID: *id}
		if *title != "" {
			req.Title = title
		}
		if *hostKind != "" {
			req.HostKind = hostKind
		}
		if *hostID != "" {
			req.HostID = hostID
		}
		if *machineID != "" {
			req.MachineID = machineID
		}
		if *presence != "" {
			req.Presence = presence
		}
		if *lifecycle != "" {
			req.Lifecycle = lifecycle
		}
		if *wakePolicy != "" {
			req.WakePolicy = wakePolicy
		}
		if *debounceMs >= 0 {
			req.DebounceMs = debounceMs
		}
		if *cooldownMs >= 0 {
			req.RemindCooldownMs = cooldownMs
		}
		resp, err := cf.client(10 * time.Second).UpsertMailbox(context.Background(), req)
		if err != nil {
			return err
		}
		return printJSON(resp)

	case "list":
		fs := flag.NewFlagSet("mailbox list", flag.ContinueOnError)
		cf := registerConnFlags(fs)
		hostID := fs.String("host-id", "", "filter by host_id")
		lifecycle := fs.String("lifecycle", "", "filter by lifecycle (active|archived|cancelled|all)")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		list, err := cf.client(10 * time.Second).ListMailboxes(context.Background(), *hostID, *lifecycle)
		if err != nil {
			return err
		}
		return printJSON(map[string]any{"mailboxes": list})

	default:
		return fmt.Errorf("unknown mailbox subcommand %q (expected upsert|list)", sub)
	}
}

func cmdPresence(args []string) error {
	fs := flag.NewFlagSet("presence", flag.ContinueOnError)
	cf := registerConnFlags(fs)
	id := fs.String("mailbox", strings.TrimSpace(os.Getenv(client.EnvBusMailbox)), "mailbox_id")
	state := fs.String("state", "", "idle|running|detached")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *state == "" && fs.NArg() > 0 {
		*state = fs.Arg(0)
	}
	resp, err := cf.client(10 * time.Second).UpdatePresence(context.Background(), model.UpdatePresenceRequest{
		MailboxID: *id,
		Presence:  *state,
	})
	if err != nil {
		return err
	}
	return printJSON(resp)
}

func cmdSay(args []string) error {
	fs := flag.NewFlagSet("say", flag.ContinueOnError)
	cf := registerConnFlags(fs)
	to := fs.String("to", "", "target mailbox_id or user")
	from := fs.String("from", strings.TrimSpace(os.Getenv(client.EnvBusMailbox)), "sender mailbox_id (default ORBIT_BUS_MAILBOX or cli)")
	replyTo := fs.String("reply-to", "", "optional msg_id to reply to")
	priority := fs.String("priority", model.PriorityNormal, "normal|urgent")
	idem := fs.String("idempotency-key", "", "optional idempotency key")
	body := fs.String("body", "", "message body (or pass as positional arg)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*from) == "" {
		*from = "cli"
	}
	msgBody := strings.TrimSpace(*body)
	if msgBody == "" && fs.NArg() > 0 {
		msgBody = strings.Join(fs.Args(), " ")
	}
	resp, err := cf.client(10 * time.Second).Say(context.Background(), model.SayRequest{
		ToMailboxID:    *to,
		FromMailboxID:  *from,
		ReplyToMsgID:   *replyTo,
		Priority:       *priority,
		Body:           msgBody,
		IdempotencyKey: *idem,
	})
	if err != nil {
		return err
	}
	return printJSON(resp)
}

func cmdRead(args []string) error {
	fs := flag.NewFlagSet("read", flag.ContinueOnError)
	cf := registerConnFlags(fs)
	mailbox := fs.String("mailbox", strings.TrimSpace(os.Getenv(client.EnvBusMailbox)), "mailbox_id")
	limit := fs.Int("limit", 20, "max messages")
	includeRead := fs.Bool("include-read", false, "include already-read messages")
	if err := fs.Parse(args); err != nil {
		return err
	}
	resp, err := cf.client(10 * time.Second).ReadMessages(context.Background(), model.ReadMessagesRequest{
		MailboxID:   *mailbox,
		Limit:       *limit,
		IncludeRead: *includeRead,
	})
	if err != nil {
		return err
	}
	return printJSON(resp)
}

func cmdNews(args []string) error {
	fs := flag.NewFlagSet("news", flag.ContinueOnError)
	cf := registerConnFlags(fs)
	mailbox := fs.String("mailbox", strings.TrimSpace(os.Getenv(client.EnvBusMailbox)), "mailbox_id")
	topic := fs.String("topic", "", "optional topic_id filter")
	limit := fs.Int("limit", 30, "max items")
	peek := fs.Bool("peek", false, "do not advance cursors")
	if err := fs.Parse(args); err != nil {
		return err
	}
	resp, err := cf.client(10 * time.Second).PullNews(context.Background(), model.PullNewsRequest{
		MailboxID: *mailbox,
		TopicID:   *topic,
		Limit:     *limit,
		Peek:      *peek,
	})
	if err != nil {
		return err
	}
	return printJSON(resp)
}

func cmdSubscribe(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: h8o-busd subscribe <upsert|delete|list> [flags]")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "upsert":
		fs := flag.NewFlagSet("subscribe upsert", flag.ContinueOnError)
		cf := registerConnFlags(fs)
		mailbox := fs.String("mailbox", strings.TrimSpace(os.Getenv(client.EnvBusMailbox)), "mailbox_id")
		topic := fs.String("topic", "", "topic_id")
		kind := fs.String("topic-kind", "", "rss|board|webhook|timer|custom")
		title := fs.String("title", "", "topic title")
		wakeMode := fs.String("wake-mode", model.WakeModeNever, "never|match|always")
		wakeFilter := fs.String("wake-filter", "", "keyword or severity:urgent|important")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		resp, err := cf.client(10 * time.Second).UpsertSubscription(context.Background(), model.UpsertSubscriptionRequest{
			MailboxID:  *mailbox,
			TopicID:    *topic,
			TopicKind:  *kind,
			TopicTitle: *title,
			WakeMode:   *wakeMode,
			WakeFilter: *wakeFilter,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)

	case "delete":
		fs := flag.NewFlagSet("subscribe delete", flag.ContinueOnError)
		cf := registerConnFlags(fs)
		mailbox := fs.String("mailbox", strings.TrimSpace(os.Getenv(client.EnvBusMailbox)), "mailbox_id")
		topic := fs.String("topic", "", "topic_id")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if err := cf.client(10 * time.Second).DeleteSubscription(context.Background(), model.DeleteSubscriptionRequest{
			MailboxID: *mailbox,
			TopicID:   *topic,
		}); err != nil {
			return err
		}
		return printJSON(map[string]any{"ok": true})

	case "list":
		fs := flag.NewFlagSet("subscribe list", flag.ContinueOnError)
		cf := registerConnFlags(fs)
		mailbox := fs.String("mailbox", strings.TrimSpace(os.Getenv(client.EnvBusMailbox)), "mailbox_id")
		includeInactive := fs.Bool("include-inactive", false, "include inactive subscriptions")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		resp, err := cf.client(10 * time.Second).ListSubscriptions(context.Background(), *mailbox, *includeInactive)
		if err != nil {
			return err
		}
		return printJSON(resp)

	default:
		return fmt.Errorf("unknown subscribe subcommand %q (expected upsert|delete|list)", sub)
	}
}

func cmdIngest(args []string) error {
	fs := flag.NewFlagSet("ingest", flag.ContinueOnError)
	cf := registerConnFlags(fs)
	topic := fs.String("topic", "", "target topic_id")
	topicKind := fs.String("topic-kind", "", "rss|board|webhook|timer|custom")
	dedupKey := fs.String("dedup-key", "", "topic dedup key")
	title := fs.String("title", "", "event title")
	summary := fs.String("summary", "", "event summary")
	eventURL := fs.String("event-url", "", "event URL")
	severity := fs.String("severity", model.SeverityInfo, "info|important|urgent")
	to := fs.String("to", "", "direct target mailbox_id")
	from := fs.String("from", "webhook", "direct sender")
	priority := fs.String("priority", model.PriorityNormal, "normal|urgent")
	body := fs.String("body", "", "direct message body")
	idem := fs.String("idempotency-key", "", "direct message idempotency key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	resp, err := cf.client(10 * time.Second).IngestEvent(context.Background(), model.IngestEventRequest{
		TopicID:        *topic,
		TopicKind:      *topicKind,
		DedupKey:       *dedupKey,
		Title:          *title,
		Summary:        *summary,
		URL:            *eventURL,
		Severity:       *severity,
		ToMailboxID:    *to,
		FromMailboxID:  *from,
		Priority:       *priority,
		Body:           *body,
		IdempotencyKey: *idem,
	})
	if err != nil {
		return err
	}
	return printJSON(resp)
}

func cmdRSS(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: h8o-busd rss <upsert|list|poll-now> [flags]")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "upsert":
		fs := flag.NewFlagSet("rss upsert", flag.ContinueOnError)
		cf := registerConnFlags(fs)
		sourceID := fs.String("source-id", "", "optional source_id")
		feedURL := fs.String("feed-url", "", "RSS 2.0 / Atom 1.0 feed URL")
		title := fs.String("title", "", "optional source title")
		pollSec := fs.Int("poll-interval-sec", model.DefaultRSSPollSec, "poll interval seconds (>= 60)")
		subscribeMailbox := fs.String("subscribe", "", "optional mailbox_id to auto-subscribe")
		wakeMode := fs.String("wake-mode", model.WakeModeNever, "never|match|always")
		wakeFilter := fs.String("wake-filter", "", "wake_filter for subscribed mailbox")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		resp, err := cf.client(10 * time.Second).UpsertRSSSource(context.Background(), model.UpsertRSSSourceRequest{
			SourceID:           *sourceID,
			FeedURL:            *feedURL,
			Title:              *title,
			PollIntervalSec:    *pollSec,
			SubscribeMailboxID: *subscribeMailbox,
			WakeMode:           *wakeMode,
			WakeFilter:         *wakeFilter,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)

	case "list":
		fs := flag.NewFlagSet("rss list", flag.ContinueOnError)
		cf := registerConnFlags(fs)
		enabledOnly := fs.Bool("enabled-only", false, "list only enabled sources")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		resp, err := cf.client(10 * time.Second).ListRSSSources(context.Background(), *enabledOnly)
		if err != nil {
			return err
		}
		return printJSON(resp)

	case "poll-now":
		fs := flag.NewFlagSet("rss poll-now", flag.ContinueOnError)
		cf := registerConnFlags(fs)
		sourceID := fs.String("source-id", "", "optional source_id (empty polls all enabled)")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		resp, err := cf.client(30 * time.Second).PollRSSNow(context.Background(), *sourceID)
		if err != nil {
			return err
		}
		return printJSON(resp)

	default:
		return fmt.Errorf("unknown rss subcommand %q (expected upsert|list|poll-now)", sub)
	}
}

func cmdSchedule(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: h8o-busd schedule <create|list|cancel> [flags]")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "create":
		fs := flag.NewFlagSet("schedule create", flag.ContinueOnError)
		cf := registerConnFlags(fs)
		owner := fs.String("owner", strings.TrimSpace(os.Getenv(client.EnvBusMailbox)), "owner_mailbox_id")
		targetKind := fs.String("target-kind", model.TargetKindDirect, "direct|topic")
		targetID := fs.String("target-id", "", "target mailbox_id or topic_id")
		ruleKind := fs.String("rule-kind", model.RuleKindOnce, "once|interval|cron")
		delaySec := fs.Int("delay-sec", -1, "delay seconds for once")
		runAt := fs.String("run-at", "", "RFC3339 timestamp for once")
		intervalSec := fs.Int("interval-sec", 0, "repeat seconds for interval")
		cronExpr := fs.String("cron", "", "5-field cron expression")
		tz := fs.String("timezone", "UTC", "IANA timezone")
		priority := fs.String("priority", model.PriorityNormal, "normal|urgent")
		title := fs.String("title", "", "title")
		body := fs.String("body", "", "body")
		maxRuns := fs.Int("max-runs", 0, "max executions (0 = unlimited for recurring)")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		req := model.CreateScheduleRequest{
			OwnerMailboxID: *owner,
			TargetKind:     *targetKind,
			TargetID:       *targetID,
			RuleKind:       *ruleKind,
			RunAt:          *runAt,
			CronExpr:       *cronExpr,
			Timezone:       *tz,
			Priority:       *priority,
			Title:          *title,
			Body:           *body,
			MaxRuns:        *maxRuns,
		}
		if *delaySec >= 0 {
			req.DelaySec = delaySec
		}
		if *intervalSec > 0 {
			req.IntervalSec = intervalSec
		}
		resp, err := cf.client(10 * time.Second).CreateSchedule(context.Background(), req)
		if err != nil {
			return err
		}
		return printJSON(resp)

	case "list":
		fs := flag.NewFlagSet("schedule list", flag.ContinueOnError)
		cf := registerConnFlags(fs)
		owner := fs.String("owner", "", "filter owner_mailbox_id")
		targetID := fs.String("target-id", "", "filter target_id")
		state := fs.String("state", "active", "active|completed|cancelled|all")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		resp, err := cf.client(10 * time.Second).ListSchedules(context.Background(), *owner, *targetID, *state)
		if err != nil {
			return err
		}
		return printJSON(resp)

	case "cancel":
		fs := flag.NewFlagSet("schedule cancel", flag.ContinueOnError)
		cf := registerConnFlags(fs)
		id := fs.String("id", "", "schedule_id")
		owner := fs.String("owner", "", "optional owner_mailbox_id check")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		resp, err := cf.client(10 * time.Second).CancelSchedule(context.Background(), model.CancelScheduleRequest{
			ScheduleID:     *id,
			OwnerMailboxID: *owner,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)

	default:
		return fmt.Errorf("unknown schedule subcommand %q (expected create|list|cancel)", sub)
	}
}

func cmdWake(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: h8o-busd wake <claim|list|ack|nack> [flags]")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "claim":
		fs := flag.NewFlagSet("wake claim", flag.ContinueOnError)
		cf := registerConnFlags(fs)
		hostID := fs.String("host-id", "local", "host_id")
		leaseOwner := fs.String("lease-owner", "cli", "lease_owner")
		limit := fs.Int("limit", 10, "max tickets")
		leaseMs := fs.Int64("lease-ms", model.DefaultLeaseMs, "lease duration ms")
		waitMs := fs.Int64("wait-ms", 0, "long-poll wait ms (max 30000)")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		timeout := time.Duration(*waitMs)*time.Millisecond + 10*time.Second
		resp, err := cf.client(timeout).ClaimWake(context.Background(), model.ClaimWakeRequest{
			HostID:     *hostID,
			LeaseOwner: *leaseOwner,
			Limit:      *limit,
			LeaseMs:    *leaseMs,
			WaitMs:     *waitMs,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)

	case "list":
		fs := flag.NewFlagSet("wake list", flag.ContinueOnError)
		cf := registerConnFlags(fs)
		hostID := fs.String("host-id", "", "filter host_id")
		mailbox := fs.String("mailbox", "", "filter mailbox_id")
		state := fs.String("state", "", "pending|leased|acked|skipped|failed|all")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		list, err := cf.client(10 * time.Second).ListWake(context.Background(), *hostID, *mailbox, *state)
		if err != nil {
			return err
		}
		return printJSON(map[string]any{"tickets": list})

	case "ack":
		fs := flag.NewFlagSet("wake ack", flag.ContinueOnError)
		cf := registerConnFlags(fs)
		ticketID := fs.String("ticket-id", "", "ticket_id")
		owner := fs.String("owner", "", "lease_owner")
		leaseOwnerAlias := fs.String("lease-owner", "", "alias for --owner")
		leaseSeq := fs.Int64("lease-seq", 0, "required lease_seq returned by wake claim")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		resolvedOwner := strings.TrimSpace(*owner)
		if resolvedOwner == "" {
			resolvedOwner = strings.TrimSpace(*leaseOwnerAlias)
		}
		resp, err := cf.client(10 * time.Second).AckWake(context.Background(), model.AckWakeRequest{
			TicketID:   *ticketID,
			LeaseOwner: resolvedOwner,
			LeaseSeq:   *leaseSeq,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)

	case "nack":
		fs := flag.NewFlagSet("wake nack", flag.ContinueOnError)
		cf := registerConnFlags(fs)
		ticketID := fs.String("ticket-id", "", "ticket_id")
		owner := fs.String("owner", "", "lease_owner")
		leaseOwnerAlias := fs.String("lease-owner", "", "alias for --owner")
		leaseSeq := fs.Int64("lease-seq", 0, "required lease_seq returned by wake claim")
		errMsg := fs.String("error", "", "reason for nack")
		retryAfterMs := fs.Int64("retry-after-ms", 0, "optional minimum backoff ms")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		resolvedOwner := strings.TrimSpace(*owner)
		if resolvedOwner == "" {
			resolvedOwner = strings.TrimSpace(*leaseOwnerAlias)
		}
		resp, err := cf.client(10 * time.Second).NackWake(context.Background(), model.NackWakeRequest{
			TicketID:     *ticketID,
			LeaseOwner:   resolvedOwner,
			LeaseSeq:     *leaseSeq,
			Error:        *errMsg,
			RetryAfterMs: *retryAfterMs,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)

	default:
		return fmt.Errorf("unknown wake subcommand %q (expected claim|list|ack|nack)", sub)
	}
}
