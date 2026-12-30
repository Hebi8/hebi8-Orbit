package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/client"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
)

const (
	defaultProtocolVersion = "2024-11-05"
	serverName             = "h8o-busd"
	serverVersion          = "0.1.0"
	maxHeaderBytes         = 16 * 1024
	maxFrameBytes          = 4 * 1024 * 1024
)

// Server implements a lightweight JSON-RPC 2.0 stdio MCP server exposing strictly
// 4 busd tools bound to a single caller mailbox_id (`bus_schedule` remains a hidden alias).
type Server struct {
	client    *client.Client
	mailboxID string
	stderr    io.Writer
}

// New creates a new busd stdio MCP server bound to mailboxID.
func New(cli *client.Client, mailboxID string, stderr io.Writer) (*Server, error) {
	id := strings.TrimSpace(mailboxID)
	if id == "" {
		return nil, errors.New("ORBIT_BUS_MAILBOX (or --mailbox) is required for mcp-serve")
	}
	if cli == nil {
		return nil, errors.New("busd client is required")
	}
	if stderr == nil {
		stderr = io.Discard
	}
	return &Server{
		client:    cli,
		mailboxID: id,
		stderr:    stderr,
	}, nil
}

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

// ToolAnnotations describes standard MCP tool behavioral hints returned in tools/list.
type ToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

// ToolDef describes an MCP tool entry returned by tools/list.
type ToolDef struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	InputSchema map[string]any   `json:"inputSchema"`
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
	Meta        map[string]any   `json:"_meta,omitempty"`
}

// ToolDefinitions returns the strict 4-tool catalog specified in
// docs/active/architecture/session-bus-daemon.md Section 4.2.
// `bus_schedule` remains supported in tools/call as a hidden execution alias.
func ToolDefinitions() []ToolDef {
	readOnly := func() *ToolAnnotations {
		return &ToolAnnotations{ReadOnlyHint: true, DestructiveHint: false, OpenWorldHint: false}
	}
	coord := func() *ToolAnnotations {
		return &ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: false}
	}
	alwaysLoadMeta := func() map[string]any {
		return map[string]any{"antigravity/alwaysLoad": true}
	}
	return []ToolDef{
		{
			Name:        "bus_say",
			Description: "Send a direct message to another session mailbox or \"user\" without ending your turn. Sender identity is bound automatically. Leave reply_to empty for normal sequential replies; only set it when answering an older message or multiple messages separately.",
			Annotations: coord(),
			Meta:        alwaysLoadMeta(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"to":              map[string]any{"type": "string", "description": "Target mailbox_id or \"user\""},
					"body":            map[string]any{"type": "string", "description": "Message body"},
					"reply_to":        map[string]any{"type": "string", "description": "Optional msg_id being replied to"},
					"priority":        map[string]any{"type": "string", "enum": []string{"normal", "urgent"}, "description": "Delivery priority (default normal)"},
					"idempotency_key": map[string]any{"type": "string", "description": "Optional deduplication key for safe retries"},
					"claim_check":     map[string]any{"type": "object", "description": "Optional Claim Check pointer (delivery_id, blob_sha256, artifact_path, ref, uri)"},
					"meta":            map[string]any{"type": "object", "description": "Optional structured JSON metadata object attached to the message"},
				},
				"required": []string{"to", "body"},
			},
		},
		{
			Name:        "bus_read",
			Description: "Read unread (or recent) direct messages addressed to this session mailbox, atomically marking returned unread messages as read and cancelling superseded pending wake tickets.",
			Annotations: readOnly(),
			Meta:        alwaysLoadMeta(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"limit":        map[string]any{"type": "integer", "description": "Max messages to return (default 20, max 100)"},
					"include_read": map[string]any{"type": "boolean", "description": "Include already-read recent messages (default false)"},
					"msg_id":       map[string]any{"type": "string", "description": "Optional exact msg_id to retrieve full message body"},
				},
			},
		},
		{
			Name:        "bus_news",
			Description: "Pull incremental feed items (RSS, shared board, webhooks, timer digests) newer than this mailbox's subscription cursor_seq. Advances cursors atomically unless peek=true.",
			Annotations: readOnly(),
			Meta:        alwaysLoadMeta(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"topic_id": map[string]any{"type": "string", "description": "Optional topic_id filter (empty pulls all subscribed topics)"},
					"limit":    map[string]any{"type": "integer", "description": "Max items to return (default 30, max 100)"},
					"peek":     map[string]any{"type": "boolean", "description": "Preview without advancing cursor_seq (default false)"},
				},
			},
		},
		{
			Name:        "bus_subscribe",
			Description: "Subscribe to wakeup events, inspect available sources, or set fallback cron/timers in priority order: (1) Webhook topics (topic_id=\"webhook:<source>\"), (2) RSS/Atom feeds (action=\"add_rss\" or topic_id=\"rss:<id>\"), (3) shared topics (e.g. group:<id>), or (4) fallback wall-clock schedules (action=\"cron\", alias \"schedule\" / tool bus_schedule, only when no event stream applies). Defaults to wake_mode=\"never\" (set \"match\" or \"always\" to wake).",
			Annotations: coord(),
			Meta:        alwaysLoadMeta(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":            map[string]any{"type": "string", "enum": []string{"list", "subscribe", "add_rss", "post_topic", "unsubscribe", "cron"}, "description": "Subscription, topic, or fallback schedule operation"},
					"topic_id":          map[string]any{"type": "string", "description": "Topic ID (e.g. webhook:<source>, rss:<id>, board:group1)"},
					"feed_url":          map[string]any{"type": "string", "description": "RSS 2.0 or Atom 1.0 URL (for add_rss)"},
					"poll_interval_sec": map[string]any{"type": "integer", "description": "RSS polling interval in seconds (>= 60, default 900)"},
					"wake_mode":         map[string]any{"type": "string", "enum": []string{"never", "match", "always"}, "description": "Wake behavior on new items (default never)"},
					"wake_filter":       map[string]any{"type": "string", "description": "Keyword or severity:urgent|important filter when wake_mode=match"},
					"title":             map[string]any{"type": "string", "description": "Item, source, or reminder title"},
					"summary":           map[string]any{"type": "string", "description": "Item summary (for post_topic)"},
					"url":               map[string]any{"type": "string", "description": "Optional item URL (for post_topic)"},
					"severity":          map[string]any{"type": "string", "enum": []string{"info", "important", "urgent"}, "description": "Item severity (for post_topic, default info)"},
					"dedup_key":         map[string]any{"type": "string", "description": "Optional deduplication key (for post_topic)"},
					"schedule_id":       map[string]any{"type": "string", "description": "Schedule ID (for unsubscribe/cancel_cron)"},
					"target_kind":       map[string]any{"type": "string", "enum": []string{"direct", "topic"}, "description": "Schedule target kind (default direct)"},
					"target_id":         map[string]any{"type": "string", "description": "Target mailbox_id or topic_id (defaults to current mailbox for direct)"},
					"rule_kind":         map[string]any{"type": "string", "enum": []string{"once", "interval", "cron"}, "description": "Schedule rule kind (auto-inferred if omitted)"},
					"delay_sec":         map[string]any{"type": "integer", "description": "Relative delay in seconds (for once schedule)"},
					"run_at":            map[string]any{"type": "string", "description": "Absolute RFC3339 timestamp (for once schedule)"},
					"interval_sec":      map[string]any{"type": "integer", "description": "Repeat interval in seconds (for interval schedule)"},
					"cron_expr":         map[string]any{"type": "string", "description": "5-field cron expression: min hour dom month dow"},
					"timezone":          map[string]any{"type": "string", "description": "IANA timezone name (default UTC)"},
					"priority":          map[string]any{"type": "string", "enum": []string{"normal", "urgent"}, "description": "Message priority (default normal)"},
					"body":              map[string]any{"type": "string", "description": "Schedule reminder message body (for action=cron)"},
					"meta":              map[string]any{"type": "object", "description": "Optional structured JSON metadata object (for action=cron)"},
					"idempotency_key":   map[string]any{"type": "string", "description": "Optional deduplication key for safe schedule creation retries (for action=cron)"},
					"max_runs":          map[string]any{"type": "integer", "description": "Max runs for recurring schedules"},
				},
				"required": []string{"action"},
			},
		},
	}
}

type frameResult struct {
	payload []byte
	framed  bool
	err     error
}

// ServeStdio reads JSON-RPC 2.0 MCP frames from r and writes responses to w until EOF or ctx cancellation.
// Supports both standard newline-delimited JSON and Content-Length framing.
// Reading runs in a dedicated goroutine; when ctx cancels, ServeStdio interrupts r (via read deadline
// or Close when supported) and waits for the reader goroutine when unblocked so no goroutine leaks.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	framesCh := make(chan frameResult)
	readerDone := make(chan struct{})
	stopCh := make(chan struct{})
	defer close(stopCh)

	go func() {
		defer close(readerDone)
		br := bufio.NewReaderSize(r, 1<<20)
		for {
			payload, framed, err := readFrame(br)
			select {
			case framesCh <- frameResult{payload: payload, framed: framed, err: err}:
			case <-stopCh:
				return
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	interruptReader := func() {
		unblocked := false
		if rd, ok := r.(interface{ SetReadDeadline(time.Time) error }); ok {
			if rd.SetReadDeadline(time.Now()) == nil {
				unblocked = true
			}
		}
		if !unblocked {
			if c, ok := r.(io.Closer); ok {
				if c.Close() == nil {
					unblocked = true
				}
			}
		}
		if unblocked {
			<-readerDone
		}
	}

	for {
		var fr frameResult
		select {
		case <-ctx.Done():
			interruptReader()
			return nil
		case fr = <-framesCh:
		}
		if errors.Is(fr.err, io.EOF) {
			return nil
		}
		if fr.err != nil {
			fmt.Fprintf(s.stderr, "h8o-busd mcp-serve: read frame error: %v\n", fr.err)
			return fr.err
		}
		if len(bytes.TrimSpace(fr.payload)) == 0 {
			continue
		}

		var req jsonRPCRequest
		if err := json.Unmarshal(fr.payload, &req); err != nil {
			resp := jsonRPCResponse{
				JSONRPC: "2.0",
				Error:   &jsonRPCError{Code: -32700, Message: "parse error: " + err.Error()},
			}
			if wErr := writeFrame(w, resp, fr.framed); wErr != nil {
				return wErr
			}
			continue
		}

		resp, hasResp := s.handleRequest(ctx, req)
		if !hasResp {
			continue
		}
		if err := writeFrame(w, resp, fr.framed); err != nil {
			return err
		}
	}
}

func (s *Server) handleRequest(ctx context.Context, req jsonRPCRequest) (jsonRPCResponse, bool) {
	isNotification := len(bytes.TrimSpace(req.ID)) == 0 || bytes.Equal(bytes.TrimSpace(req.ID), []byte("null"))

	switch req.Method {
	case "initialize":
		protoVer := defaultProtocolVersion
		if len(req.Params) > 0 {
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			if json.Unmarshal(req.Params, &p) == nil && strings.TrimSpace(p.ProtocolVersion) != "" {
				protoVer = strings.TrimSpace(p.ProtocolVersion)
			}
		}
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": protoVer,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    serverName,
					"version": serverVersion,
				},
			},
		}, true

	case "notifications/initialized", "initialized", "notifications/cancelled":
		return jsonRPCResponse{}, false

	case "ping":
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}, !isNotification

	case "tools/list":
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": ToolDefinitions(),
			},
		}, true

	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &jsonRPCError{Code: -32602, Message: "invalid params: " + err.Error()},
			}, true
		}
		text, isErr := s.executeTool(ctx, params.Name, params.Arguments)
		result := map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": text},
			},
		}
		if isErr {
			result["isError"] = true
		}
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  result,
		}, true

	default:
		if isNotification {
			return jsonRPCResponse{}, false
		}
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &jsonRPCError{Code: -32601, Message: "method not found: " + req.Method},
		}, true
	}
}

func (s *Server) executeTool(ctx context.Context, name string, args map[string]any) (string, bool) {
	if args == nil {
		args = map[string]any{}
	}

	var (
		resObj    any
		err       error
		piggyback = true
	)

	switch name {
	case "bus_say":
		to := strArg(args, "to")
		body := strArg(args, "body")
		if to == "" || body == "" {
			return "to and body are required", true
		}
		metaObj, mErr := objectArg(args, "meta")
		if mErr != nil {
			return mErr.Error(), true
		}
		ccObj, cErr := claimCheckArg(args, "claim_check", "claimCheck")
		if cErr != nil {
			return cErr.Error(), true
		}
		var metaRaw json.RawMessage
		if len(metaObj) > 0 || len(ccObj) > 0 {
			merged := make(map[string]any, len(metaObj)+1)
			for k, v := range metaObj {
				merged[k] = v
			}
			if len(ccObj) > 0 {
				merged["claim_check"] = ccObj
			}
			encoded, jErr := json.Marshal(merged)
			if jErr != nil {
				return fmt.Sprintf("marshal meta: %v", jErr), true
			}
			metaRaw = encoded
		}
		// Caller identity is strictly bound to s.mailboxID; any spoofed from field is ignored.
		resObj, err = s.client.Say(ctx, model.SayRequest{
			ToMailboxID:    to,
			FromMailboxID:  s.mailboxID,
			ReplyToMsgID:   strArg(args, "reply_to", "replyTo"),
			Priority:       strArg(args, "priority"),
			Body:           body,
			Meta:           metaRaw,
			IdempotencyKey: strArg(args, "idempotency_key", "idempotencyKey"),
		})

	case "bus_read":
		piggyback = false
		limit, _ := intArg(args, "limit")
		includeRead, _ := boolArg(args, "include_read", "includeRead")
		resObj, err = s.client.ReadMessages(ctx, model.ReadMessagesRequest{
			MailboxID:   s.mailboxID,
			Limit:       limit,
			IncludeRead: includeRead,
			MsgID:       strArg(args, "msg_id", "msgId"),
		})

	case "bus_news":
		limit, _ := intArg(args, "limit")
		peek, _ := boolArg(args, "peek")
		resObj, err = s.client.PullNews(ctx, model.PullNewsRequest{
			MailboxID: s.mailboxID,
			TopicID:   strArg(args, "topic_id"),
			Limit:     limit,
			Peek:      peek,
		})

	case "bus_subscribe":
		resObj, err = s.execSubscribe(ctx, args)

	case "bus_schedule":
		resObj, err = s.execSchedule(ctx, args)

	default:
		return fmt.Sprintf("unknown tool %q", name), true
	}

	if err != nil {
		fmt.Fprintf(s.stderr, "h8o-busd mcp-serve: tool %s error: %v\n", name, err)
		return err.Error(), true
	}

	raw, err := json.Marshal(resObj)
	if err != nil {
		return err.Error(), true
	}

	if piggyback {
		if check, hErr := s.client.HookCheck(ctx, s.mailboxID, true); hErr == nil && check.UnreadCount > 0 {
			var obj map[string]any
			if json.Unmarshal(raw, &obj) == nil && obj != nil {
				obj["unread_direct"] = check.UnreadCount
				obj["unread_hint"] = fmt.Sprintf("You have %d unread direct message(s); call bus_read to inspect.", check.UnreadCount)
				if enriched, mErr := json.Marshal(obj); mErr == nil {
					raw = enriched
				}
			}
		}
	}

	return string(raw), false
}

func (s *Server) execSubscribe(ctx context.Context, args map[string]any) (any, error) {
	action := strings.ToLower(strArg(args, "action"))
	switch action {
	case "list":
		subs, err := s.client.ListSubscriptions(ctx, s.mailboxID, false)
		if err != nil {
			return nil, err
		}
		subList := subs.Subscriptions
		if subList == nil {
			subList = []model.Subscription{}
		}
		rssSources := []model.RSSSource{}
		if rssResp, rErr := s.client.ListRSSSources(ctx, false); rErr == nil && rssResp.Sources != nil {
			rssSources = rssResp.Sources
		}
		schedules := []model.Schedule{}
		if schedResp, sErr := s.client.ListSchedules(ctx, s.mailboxID, "", model.ScheduleStateActive); sErr == nil && schedResp.Schedules != nil {
			schedules = schedResp.Schedules
		}
		return struct {
			Sources struct {
				RSS []model.RSSSource `json:"rss"`
			} `json:"sources"`
			Subscriptions []model.Subscription `json:"subscriptions"`
			Schedules     []model.Schedule     `json:"schedules"`
		}{
			Sources: struct {
				RSS []model.RSSSource `json:"rss"`
			}{RSS: rssSources},
			Subscriptions: subList,
			Schedules:     schedules,
		}, nil

	case "subscribe":
		topicID := strArg(args, "topic_id")
		if topicID == "" {
			return nil, errors.New("topic_id is required for action=subscribe")
		}
		active := true
		return s.client.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{
			MailboxID:  s.mailboxID,
			TopicID:    topicID,
			TopicTitle: strArg(args, "title"),
			WakeMode:   strArg(args, "wake_mode"),
			WakeFilter: strArg(args, "wake_filter"),
			Active:     &active,
		})

	case "unsubscribe":
		topicID := strArg(args, "topic_id")
		if schedID := strArg(args, "schedule_id"); schedID != "" && topicID == "" {
			return s.execSchedule(ctx, map[string]any{
				"action":      "cancel",
				"schedule_id": schedID,
			})
		}
		if topicID == "" {
			return nil, errors.New("topic_id is required for action=unsubscribe")
		}
		if err := s.client.DeleteSubscription(ctx, model.DeleteSubscriptionRequest{
			MailboxID: s.mailboxID,
			TopicID:   topicID,
		}); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "topic_id": topicID}, nil

	case "cron", "schedule", "timer":
		schedArgs := make(map[string]any, len(args)+2)
		for k, v := range args {
			schedArgs[k] = v
		}
		schedArgs["action"] = "create"
		if strArg(schedArgs, "rule_kind") == "" {
			switch {
			case strArg(schedArgs, "cron_expr") != "":
				schedArgs["rule_kind"] = model.RuleKindCron
			case func() bool { n, ok := intArg(schedArgs, "interval_sec"); return ok && n > 0 }():
				schedArgs["rule_kind"] = model.RuleKindInterval
			default:
				schedArgs["rule_kind"] = model.RuleKindOnce
			}
		}
		return s.execSchedule(ctx, schedArgs)

	case "cancel_cron", "cancel_schedule", "cancel":
		return s.execSchedule(ctx, map[string]any{
			"action":      "cancel",
			"schedule_id": strArg(args, "schedule_id"),
		})

	case "add_rss":
		feedURL := strArg(args, "feed_url")
		if feedURL == "" {
			return nil, errors.New("feed_url is required for action=add_rss")
		}
		pollSec, _ := intArg(args, "poll_interval_sec")
		return s.client.UpsertRSSSource(ctx, model.UpsertRSSSourceRequest{
			FeedURL:            feedURL,
			Title:              strArg(args, "title"),
			PollIntervalSec:    pollSec,
			SubscribeMailboxID: s.mailboxID,
			WakeMode:           strArg(args, "wake_mode"),
			WakeFilter:         strArg(args, "wake_filter"),
		})

	case "post_topic":
		topicID := strArg(args, "topic_id")
		title := strArg(args, "title")
		summary := strArg(args, "summary")
		if topicID == "" {
			return nil, errors.New("topic_id is required for action=post_topic")
		}
		if title == "" && summary == "" {
			return nil, errors.New("title or summary is required for action=post_topic")
		}
		payload, _ := json.Marshal(map[string]any{"author_mailbox_id": s.mailboxID})
		return s.client.IngestEvent(ctx, model.IngestEventRequest{
			TopicID:  topicID,
			DedupKey: strArg(args, "dedup_key", "dedupKey"),
			Title:    title,
			Summary:  summary,
			URL:      strArg(args, "url"),
			Severity: strArg(args, "severity"),
			Payload:  payload,
		})

	default:
		return nil, fmt.Errorf("invalid bus_subscribe action %q", action)
	}
}

func (s *Server) execSchedule(ctx context.Context, args map[string]any) (any, error) {
	action := strArg(args, "action")
	switch action {
	case "list":
		return s.client.ListSchedules(ctx, s.mailboxID, "", "active")

	case "cancel":
		scheduleID := strArg(args, "schedule_id")
		if scheduleID == "" {
			return nil, errors.New("schedule_id is required for action=cancel")
		}
		return s.client.CancelSchedule(ctx, model.CancelScheduleRequest{
			ScheduleID:     scheduleID,
			OwnerMailboxID: s.mailboxID,
		})

	case "create":
		targetKind := strArg(args, "target_kind")
		if targetKind == "" {
			targetKind = model.TargetKindDirect
		}
		targetID := strArg(args, "target_id")
		if targetID == "" && targetKind == model.TargetKindDirect {
			targetID = s.mailboxID
		}
		metaObj, mErr := objectArg(args, "meta")
		if mErr != nil {
			return nil, mErr
		}
		var metaRaw json.RawMessage
		if len(metaObj) > 0 {
			encoded, jErr := json.Marshal(metaObj)
			if jErr != nil {
				return nil, fmt.Errorf("marshal meta: %w", jErr)
			}
			metaRaw = encoded
		}
		req := model.CreateScheduleRequest{
			IdempotencyKey: strArg(args, "idempotency_key", "idempotencyKey"),
			OwnerMailboxID: s.mailboxID,
			TargetKind:     targetKind,
			TargetID:       targetID,
			RuleKind:       strArg(args, "rule_kind", "ruleKind"),
			RunAt:          strArg(args, "run_at", "runAt"),
			CronExpr:       strArg(args, "cron_expr", "cronExpr"),
			Timezone:       strArg(args, "timezone"),
			Priority:       strArg(args, "priority"),
			Title:          strArg(args, "title"),
			Body:           strArg(args, "body"),
			Meta:           metaRaw,
		}
		if v, ok := intArg(args, "delay_sec"); ok {
			req.DelaySec = &v
		}
		if v, ok := intArg(args, "interval_sec"); ok {
			req.IntervalSec = &v
		}
		if v, ok := intArg(args, "max_runs"); ok && v > 0 {
			req.MaxRuns = v
		}
		return s.client.CreateSchedule(ctx, req)

	default:
		return nil, fmt.Errorf("invalid bus_schedule action %q", action)
	}
}

func strArg(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func boolArg(m map[string]any, keys ...string) (bool, bool) {
	for _, k := range keys {
		if v, ok := m[k].(bool); ok {
			return v, true
		}
	}
	return false, false
}

func intArg(m map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			return int(v), true
		case int:
			return v, true
		}
	}
	return 0, false
}

func objectArg(m map[string]any, keys ...string) (map[string]any, error) {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case map[string]any:
			return v, nil
		case string:
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				return nil, nil
			}
			var parsed map[string]any
			if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
				return nil, fmt.Errorf("%s must be a JSON object: %w", k, err)
			}
			return parsed, nil
		default:
			return nil, fmt.Errorf("%s must be a JSON object", k)
		}
	}
	return nil, nil
}

func claimCheckArg(m map[string]any, keys ...string) (map[string]any, error) {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case map[string]any:
			return v, nil
		case string:
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				return nil, nil
			}
			if strings.HasPrefix(trimmed, "{") {
				var parsed map[string]any
				if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
					return nil, fmt.Errorf("%s must be a valid JSON object: %w", k, err)
				}
				return parsed, nil
			}
			return map[string]any{"ref": trimmed}, nil
		default:
			return nil, fmt.Errorf("%s must be a JSON object or reference string", k)
		}
	}
	return nil, nil
}

func readLineBounded(br *bufio.Reader, maxBytes int) (string, bool, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(buf)+len(frag) > maxBytes {
			return "", false, fmt.Errorf("input line exceeds maximum size of %d bytes", maxBytes)
		}
		buf = append(buf, frag...)
		if err == nil {
			return string(buf), false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(buf) == 0 {
				return "", true, io.EOF
			}
			return string(buf), true, nil
		}
		return "", false, err
	}
}

func readFrame(br *bufio.Reader) ([]byte, bool, error) {
	for {
		line, hitEOF, err := readLineBounded(br, maxFrameBytes)
		if err != nil {
			return nil, false, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if hitEOF {
				return nil, false, io.EOF
			}
			continue
		}
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			return []byte(trimmed), false, nil
		}
		if strings.HasPrefix(strings.ToLower(trimmed), "content-length:") {
			headerBytes := len(line)
			if headerBytes > maxHeaderBytes {
				return nil, true, fmt.Errorf("MCP headers exceed maximum size of %d bytes", maxHeaderBytes)
			}
			lengthStr := strings.TrimSpace(trimmed[len("content-length:"):])
			n, convErr := strconv.Atoi(lengthStr)
			if convErr != nil || n <= 0 || n > maxFrameBytes {
				return nil, true, fmt.Errorf("invalid Content-Length %q (allowed 1..%d)", lengthStr, maxFrameBytes)
			}
			if hitEOF {
				return nil, true, io.ErrUnexpectedEOF
			}
			for {
				remainingHeader := maxHeaderBytes - headerBytes
				if remainingHeader <= 0 {
					return nil, true, fmt.Errorf("MCP headers exceed maximum size of %d bytes", maxHeaderBytes)
				}
				hLine, hEOF, hErr := readLineBounded(br, remainingHeader)
				if hErr != nil {
					if errors.Is(hErr, io.EOF) {
						return nil, true, io.ErrUnexpectedEOF
					}
					return nil, true, hErr
				}
				headerBytes += len(hLine)
				if strings.TrimSpace(hLine) == "" {
					break
				}
				if hEOF {
					return nil, true, io.ErrUnexpectedEOF
				}
			}
			buf := make([]byte, n)
			if _, rErr := io.ReadFull(br, buf); rErr != nil {
				if errors.Is(rErr, io.EOF) {
					return nil, true, io.ErrUnexpectedEOF
				}
				return nil, true, rErr
			}
			return buf, true, nil
		}
		if hitEOF {
			return []byte(trimmed), false, nil
		}
	}
}

func writeFrame(w io.Writer, resp jsonRPCResponse, contentLengthFramed bool) error {
	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	if contentLengthFramed {
		if _, err := fmt.Fprintf(w, "Content-Length: %d\r\n\r\n", len(data)); err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}
	_, err = w.Write(append(data, '\n'))
	return err
}
