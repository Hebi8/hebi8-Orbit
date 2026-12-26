package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	defaultProtocolVersion = "2024-11-05"
	serverName             = "orbit"
	serverVersion          = "0.3.2"
	maxHeaderBytes         = 16 * 1024
	maxFrameBytes          = 4 * 1024 * 1024
)

// DelegateBackend executes the 5 Orbit sub-session delegation operations against the local Runner socket.
type DelegateBackend interface {
	CallDelegate(ctx context.Context, action string, payload map[string]any) ([]byte, error)
}

// SocketBackend calls Orbit Runner's Unix domain socket /delegate/<action> endpoints with X-Orbit-Delegate-Token.
type SocketBackend struct {
	SockPath      string
	DelegateToken string
	HTTPClient    *http.Client
}

// NewSocketBackend creates a SocketBackend talking over sockPath using delegateToken.
func NewSocketBackend(sockPath, delegateToken string) *SocketBackend {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
	}
	return &SocketBackend{
		SockPath:      sockPath,
		DelegateToken: delegateToken,
		HTTPClient: &http.Client{
			Transport: transport,
			Timeout:   30 * time.Second,
		},
	}
}

// CallDelegate posts payload to /delegate/<action> on the Runner Unix socket.
func (b *SocketBackend) CallDelegate(ctx context.Context, action string, payload map[string]any) ([]byte, error) {
	if strings.TrimSpace(b.SockPath) == "" {
		return nil, errors.New("ORBIT_RUNNER_SOCK is not set")
	}
	tok := strings.TrimSpace(b.DelegateToken)
	if tok == "" && action != "bus-hook-check" {
		return nil, errors.New("ORBIT_DELEGATE_TOKEN is not set")
	}
	if payload == nil {
		payload = map[string]any{}
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/delegate/"+action, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok != "" {
		req.Header.Set("X-Orbit-Delegate-Token", tok)
	}

	resp, err := b.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call runner socket /delegate/%s: %w", action, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = resp.Status
		}
		return nil, fmt.Errorf("delegate %s failed (%d): %s", action, resp.StatusCode, msg)
	}
	return raw, nil
}

// Server implements a lightweight JSON-RPC 2.0 stdio MCP server exposing exactly 5 Orbit sub-session tools.
type Server struct {
	backend DelegateBackend
	stderr  io.Writer
}

// New creates a new Orbit MCP stdio server.
func New(backend DelegateBackend, stderr io.Writer) *Server {
	if stderr == nil {
		stderr = io.Discard
	}
	return &Server{
		backend: backend,
		stderr:  stderr,
	}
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
	confirm func(context.Context) error
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type mcpToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

type mcpToolDef struct {
	Name        string              `json:"name"`
	Description string              `json:"description"`
	InputSchema map[string]any      `json:"inputSchema"`
	Annotations *mcpToolAnnotations `json:"annotations,omitempty"`
}

// ToolDefinitions returns the built-in 12-tool catalog exposed by h8o mcp-serve
// (7 Orbit sub-session/board tools + 5 Session Bus tools).
func ToolDefinitions() []mcpToolDef {
	readOnly := func() *mcpToolAnnotations {
		return &mcpToolAnnotations{ReadOnlyHint: true, DestructiveHint: false, OpenWorldHint: false}
	}
	coord := func() *mcpToolAnnotations {
		return &mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: false}
	}
	return []mcpToolDef{
		{
			Name:        "orbit_spawn_child",
			Description: "Spawn an observable Orbit child session (max depth = 1; child sessions cannot spawn grandchildren, and PA/Hebi8 sessions cannot attach child sessions). Results are delivered back automatically when it finishes.",
			Annotations: coord(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"goal":          map[string]any{"type": "string", "description": "Clear goal and acceptance criteria for the child session"},
					"title":         map[string]any{"type": "string", "description": "Short display title"},
					"role":          map[string]any{"type": "string", "description": "Optional role label (e.g. reviewer, backend, researcher)"},
					"project_id":    map[string]any{"type": "string", "description": "Target project ID (defaults to parent project)"},
					"machine_id":    map[string]any{"type": "string", "description": "Optional target machine ID"},
					"adapter":       map[string]any{"type": "string", "enum": []string{"agy", "claude", "codex"}, "description": "Optional agent adapter"},
					"model":         map[string]any{"type": "string", "description": "Optional model override"},
					"effort":        map[string]any{"type": "string", "description": "Optional thought/effort level"},
					"mode":          map[string]any{"type": "string", "description": "Optional permission mode (ask|auto|full|yolo)"},
					"use_worktree":  map[string]any{"type": "boolean", "description": "Override Git worktree isolation"},
					"notify_parent": map[string]any{"type": "boolean", "description": "Auto-report completion to parent (default true)"},
					"settle_policy": map[string]any{"type": "string", "enum": []string{"immediate", "barrier"}, "description": "Parent wake policy: barrier (default for agent spawns, merges same-turn siblings) or immediate"},
					"barrier_group": map[string]any{"type": "string", "description": "Optional fan-in barrier group name (defaults to current parent attempt ID when settle_policy=barrier)"},
					"after_task_id": map[string]any{"type": "string", "description": "Optional predecessor sibling child task ID for serial pipeline execution"},
					"review_gate": map[string]any{
						"type":        "object",
						"description": "Optional Hub-managed Worker <-> Reviewer bounded revision gate with optional 1-shot 3rd-party Arbiter (keeps depth=1)",
						"properties": map[string]any{
							"adapter":          map[string]any{"type": "string", "enum": []string{"agy", "claude", "codex"}},
							"model":            map[string]any{"type": "string"},
							"effort":           map[string]any{"type": "string"},
							"rubric":           map[string]any{"type": "string"},
							"max_rounds":       map[string]any{"type": "integer", "description": "Max Worker <-> Reviewer revision rounds (default 2, max 3)"},
							"allowed_files":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional allowed file paths or glob patterns (e.g. internal/hub/**)"},
							"closed_decisions": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Immutable non-goals / closed decisions that Reviewer must not challenge"},
							"arbiter": map[string]any{
								"type":        "object",
								"description": "Optional 1-shot 3rd-party heterogeneous Arbiter settings before Parent escalation",
								"properties": map[string]any{
									"disabled": map[string]any{"type": "boolean"},
									"adapter":  map[string]any{"type": "string", "enum": []string{"agy", "claude", "codex"}},
									"model":    map[string]any{"type": "string"},
									"effort":   map[string]any{"type": "string"},
								},
							},
						},
					},
					"tags": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional routing tags for this child session"},
				},
				"required": []string{"goal"},
			},
		},
		{
			Name:        "orbit_list_children",
			Description: "List child sessions spawned from this top-level session, or peer sibling sessions sharing the same parent when called from a child session (with optional available machines and projects for top-level sessions).",
			Annotations: readOnly(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"include_archived": map[string]any{"type": "boolean", "description": "Include archived child or sibling sessions"},
					"include_targets":  map[string]any{"type": "boolean", "description": "Also return compact available machines and projects (top-level sessions only)"},
				},
			},
		},
		{
			Name:        "orbit_send_child",
			Description: "Send a follow-up message to a child session (from its parent) or a same-parent sibling session (from a peer child), or manage its queued pending inputs (action: send | list_queue | withdraw | replace).",
			Annotations: coord(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"child_task_id": map[string]any{"type": "string", "description": "Target child or same-parent sibling task ID"},
					"action":        map[string]any{"type": "string", "enum": []string{"send", "list_queue", "withdraw", "replace"}, "description": "Operation to perform (default send)"},
					"input_id":      map[string]any{"type": "string", "description": "Queued pending input ID (required for action=withdraw or action=replace)"},
					"message":       map[string]any{"type": "string", "description": "Instruction to send (required for action=send or action=replace)"},
					"mode":          map[string]any{"type": "string", "enum": []string{"queue", "steer"}, "description": "Delivery mode for action=send (default queue)"},
				},
				"required": []string{"child_task_id"},
			},
		},
		{
			Name:        "orbit_read_child",
			Description: "Read compact per-turn transcript (prompts, replies, tool counts, delivery stats) of a child session or a same-parent sibling session.",
			Annotations: readOnly(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"child_task_id": map[string]any{"type": "string", "description": "Target child or same-parent sibling task ID"},
					"limit":         map[string]any{"type": "integer", "description": "Max recent turns to return (default 10)"},
				},
				"required": []string{"child_task_id"},
			},
		},
		{
			Name:        "orbit_cancel_child",
			Description: "Cancel an active attempt on a direct child session (parent sessions only; sibling sessions cannot cancel each other).",
			Annotations: coord(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"child_task_id": map[string]any{"type": "string", "description": "Target direct child task ID"},
					"reason":        map[string]any{"type": "string", "description": "Optional cancellation reason"},
				},
				"required": []string{"child_task_id"},
			},
		},
		{
			Name:        "orbit_board_read",
			Description: "Read recent messages and member states from the shared Board of this task group (accessible by the top-level parent session and its direct child sessions).",
			Annotations: readOnly(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"before_seq": map[string]any{"type": "integer", "description": "Optional pagination cursor: return messages strictly before this seq"},
					"limit":      map[string]any{"type": "integer", "description": "Max recent board messages to return (default 50)"},
				},
			},
		},
		{
			Name:        "orbit_board_post",
			Description: "Post a progress update, decision, finding, or shared context message to the shared Board of this task group (parent and direct child sessions).",
			Annotations: coord(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"body":           map[string]any{"type": "string", "description": "Message body to post to the shared Board"},
					"target_mention": map[string]any{"type": "string", "description": "Optional @mention targeting a sibling title/taskId or @parent"},
					"pinned":         map[string]any{"type": "boolean", "description": "Pin this message as a Group Charter or verified research brief projected to all child sessions"},
				},
				"required": []string{"body"},
			},
		},
		{
			Name:        "bus_say",
			Description: "Send a message without ending your turn: use to=\"user\" for a live mid-turn reply on the current session timeline, \"@parent\" for the parent session, \"@root\" (leaf workers only with priority=\"urgent\" for emergency escalation to root/Hebi8), an authorized session taskId (tsk_...), or fanout selectors (@all/@alls/@proj:<id>/@tag:<tag>; global fanout is Hebi8-only and defaults to wake=false silent delivery).",
			Annotations: coord(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"to":              map[string]any{"type": "string", "description": "Target: \"user\", \"@parent\", \"@root\" (urgent leaf loop), authorized session taskId (tsk_...), or fanout selector (@all, @alls, @proj:<id>, @proj:<id>:alls, @tag:<tag>)"},
					"end":             map[string]any{"type": "boolean", "description": "Mark this to=user bubble as the final answer, without stopping the attempt. Omit for progress."},
					"body":            map[string]any{"type": "string", "description": "Message body"},
					"reply_to":        map[string]any{"type": "string", "description": "Optional msg_id being replied to"},
					"priority":        map[string]any{"type": "string", "enum": []string{"normal", "urgent"}, "description": "Delivery priority (default normal)"},
					"idempotency_key": map[string]any{"type": "string", "description": "Optional deduplication key for safe retries"},
					"wake":            map[string]any{"type": "boolean", "description": "For fanout selectors, whether to wake idle sessions (default false = silent delivery)"},
					"claim_check":     map[string]any{"type": "object", "description": "Optional structured Claim Check pointer (delivery_id, blob_sha256, artifact_path, ref, uri) preserved when wake prompt is compacted"},
				},
				"required": []string{"to", "body"},
			},
		},
		{
			Name:        "bus_read",
			Description: "Read unread (or recent) direct messages addressed to this session mailbox, or fetch one exact message by msg_id (for Claim Check full-body retrieval regardless of read state or 100-message window). Human follow-ups come first. Adapt the current turn to them. Queued inputs are acknowledged after delivery, without interrupting the turn.",
			Annotations: readOnly(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"limit":        map[string]any{"type": "integer", "description": "Max messages to return (default 20, max 100)"},
					"include_read": map[string]any{"type": "boolean", "description": "Include already-read recent messages (default false)"},
					"msg_id":       map[string]any{"type": "string", "description": "Optional exact message ID to retrieve its complete body (bypasses read state and 100-message pagination window)"},
				},
			},
		},
		{
			Name:        "bus_news",
			Description: "Pull incremental subscribed feed items (RSS, shared topics, webhooks, timer digests) newer than this session's cursor. Advances cursors atomically unless peek=true.",
			Annotations: readOnly(),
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
			Description: "Manage this session's topic subscriptions, register an RSS/Atom feed source, or publish an item to a topic. Defaults to wake_mode=\"never\" (accumulate into bus_news without empty wakes).",
			Annotations: coord(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":            map[string]any{"type": "string", "enum": []string{"list", "subscribe", "unsubscribe", "add_rss", "post_topic"}, "description": "Subscription or topic operation"},
					"topic_id":          map[string]any{"type": "string", "description": "Topic ID (e.g. webhook:ci, board:group1)"},
					"feed_url":          map[string]any{"type": "string", "description": "RSS 2.0 or Atom 1.0 URL (for add_rss)"},
					"poll_interval_sec": map[string]any{"type": "integer", "description": "RSS polling interval in seconds (>= 60, default 900)"},
					"wake_mode":         map[string]any{"type": "string", "enum": []string{"never", "match", "always"}, "description": "Wake behavior on new items (default never)"},
					"wake_filter":       map[string]any{"type": "string", "description": "Keyword or severity:urgent|important filter when wake_mode=match"},
					"title":             map[string]any{"type": "string", "description": "Item or source title"},
					"summary":           map[string]any{"type": "string", "description": "Item summary (for post_topic)"},
					"dedup_key":         map[string]any{"type": "string", "description": "Optional deduplication key (for post_topic)"},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "bus_schedule",
			Description: "Create, list, or cancel scheduled reminders bound to this session's lifecycle. One-shot timers self-complete on fire; active schedules auto-cancel when this session archives or cancels.",
			Annotations: coord(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":       map[string]any{"type": "string", "enum": []string{"create", "list", "cancel"}, "description": "Schedule operation"},
					"schedule_id":  map[string]any{"type": "string", "description": "Schedule ID (for cancel)"},
					"target_kind":  map[string]any{"type": "string", "enum": []string{"direct", "topic"}, "description": "Delivery target kind (default direct)"},
					"target_id":    map[string]any{"type": "string", "description": "Target taskId, @parent, spawn:<projectId> (top-level only), or topic_id (defaults to current session for direct)"},
					"rule_kind":    map[string]any{"type": "string", "enum": []string{"once", "interval", "cron"}, "description": "Schedule rule kind (for create)"},
					"delay_sec":    map[string]any{"type": "integer", "description": "Relative delay in seconds (for once)"},
					"run_at":       map[string]any{"type": "string", "description": "Absolute RFC3339 timestamp (for once)"},
					"interval_sec": map[string]any{"type": "integer", "description": "Repeat interval in seconds (for interval)"},
					"cron_expr":    map[string]any{"type": "string", "description": "5-field cron expression: min hour dom month dow (for cron)"},
					"timezone":     map[string]any{"type": "string", "description": "IANA timezone name (default UTC)"},
					"priority":     map[string]any{"type": "string", "enum": []string{"normal", "urgent"}, "description": "Message priority (default normal)"},
					"title":        map[string]any{"type": "string", "description": "Optional reminder title"},
					"body":         map[string]any{"type": "string", "description": "Reminder message body"},
					"meta":         map[string]any{"type": "object", "description": "Optional metadata object (e.g. adapter/model/title/tags/machine_id for spawn:<projectId>)"},
					"max_runs":     map[string]any{"type": "integer", "description": "Optional max executions for recurring schedules"},
				},
				"required": []string{"action"},
			},
		},
	}
}

// ServeStdio reads JSON-RPC 2.0 MCP frames from r and writes responses to w until EOF or ctx cancellation.
// Supports both standard MCP newline-delimited JSON and Content-Length LSP-style framing.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return nil
		}
		payload, framed, err := readFrame(br)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			fmt.Fprintf(s.stderr, "h8o mcp-serve: read frame error: %v\n", err)
			return err
		}
		if len(bytes.TrimSpace(payload)) == 0 {
			continue
		}

		var req jsonRPCRequest
		if err := json.Unmarshal(payload, &req); err != nil {
			resp := jsonRPCResponse{
				JSONRPC: "2.0",
				Error:   &jsonRPCError{Code: -32700, Message: "parse error: " + err.Error()},
			}
			if wErr := writeFrame(w, resp, framed); wErr != nil {
				return wErr
			}
			continue
		}

		resp, hasResp := s.handleRequest(ctx, req)
		if !hasResp {
			continue
		}
		if err := writeFrame(w, resp, framed); err != nil {
			return err
		}
		if resp.confirm != nil {
			if err := resp.confirm(ctx); err != nil {
				fmt.Fprintf(s.stderr, "h8o mcp-serve: bus_read receipt: %v\n", err)
			}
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
		var confirm func(context.Context) error
		if params.Name == "bus_read" && !isErr {
			body, ack, err := SplitBusRead([]byte(text), s.backend)
			if err != nil {
				text, isErr = err.Error(), true
			} else {
				text, confirm = string(body), ack
			}
		}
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
			confirm: confirm,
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
	if s.backend == nil {
		return "orbit delegate backend is not configured", true
	}
	if args == nil {
		args = map[string]any{}
	}

	var (
		action  string
		payload map[string]any
	)

	switch name {
	case "orbit_spawn_child":
		goal := strArg(args, "goal")
		if goal == "" {
			return "goal is required", true
		}
		action = "spawn"
		payload = map[string]any{"goal": goal}
		if v := strArg(args, "title"); v != "" {
			payload["title"] = v
		}
		if v := strArg(args, "role"); v != "" {
			payload["role"] = v
		}
		if v := strArg(args, "project_id", "projectId"); v != "" {
			payload["projectId"] = v
		}
		if v := strArg(args, "machine_id", "machineId"); v != "" {
			payload["machineId"] = v
		}
		if v := strArg(args, "adapter"); v != "" {
			payload["adapter"] = v
		}
		cfg := map[string]string{}
		if v := strArg(args, "model"); v != "" {
			cfg["model"] = v
		}
		if v := strArg(args, "effort", "thought_level"); v != "" {
			cfg["thought_level"] = v
		}
		if v := strArg(args, "mode"); v != "" {
			cfg["mode"] = v
		}
		if len(cfg) > 0 {
			payload["config"] = cfg
		}
		if v, ok := boolArg(args, "use_worktree", "useWorktree"); ok {
			payload["useWorktree"] = v
		}
		if v, ok := boolArg(args, "notify_parent", "notifyParent"); ok {
			payload["notifyParent"] = v
		}
		if v := strArg(args, "settle_policy", "settlePolicy"); v != "" {
			payload["settlePolicy"] = v
		}
		if v := strArg(args, "barrier_group", "barrierGroup"); v != "" {
			payload["barrierGroup"] = v
		}
		if v := strArg(args, "after_task_id", "afterTaskId"); v != "" {
			payload["afterTaskId"] = v
		}
		if rgRaw, ok := args["review_gate"]; ok && rgRaw != nil {
			if rgMap, ok := rgRaw.(map[string]any); ok {
				payload["reviewGate"] = normalizeReviewGateMap(rgMap)
			}
		} else if rgRaw, ok := args["reviewGate"]; ok && rgRaw != nil {
			if rgMap, ok := rgRaw.(map[string]any); ok {
				payload["reviewGate"] = normalizeReviewGateMap(rgMap)
			}
		}
		if tags := strSliceArg(args, "tags"); len(tags) > 0 {
			payload["tags"] = tags
		}

	case "orbit_list_children":
		action = "list"
		payload = map[string]any{}
		if v, ok := boolArg(args, "include_archived", "includeArchived"); ok {
			payload["includeArchived"] = v
		}
		if v, ok := boolArg(args, "include_targets", "includeTargets"); ok {
			payload["includeTargets"] = v
		}

	case "orbit_send_child":
		childID := strArg(args, "child_task_id", "childTaskId")
		if childID == "" {
			return "child_task_id is required", true
		}
		subAction := strings.ToLower(strArg(args, "action"))
		if subAction == "" {
			subAction = "send"
		}
		action = "send"
		payload = map[string]any{
			"childTaskId": childID,
			"action":      subAction,
		}
		switch subAction {
		case "send":
			msg := strArg(args, "message")
			if msg == "" {
				return "child_task_id and message are required", true
			}
			payload["message"] = msg
			if v := strArg(args, "mode"); v != "" {
				payload["mode"] = v
			}
		case "list_queue":
			// No extra fields required.
		case "withdraw":
			inputID := strArg(args, "input_id", "inputId")
			if inputID == "" {
				return "input_id is required for action=withdraw", true
			}
			payload["inputId"] = inputID
		case "replace":
			inputID := strArg(args, "input_id", "inputId")
			msg := strArg(args, "message")
			if inputID == "" || msg == "" {
				return "input_id and message are required for action=replace", true
			}
			payload["inputId"] = inputID
			payload["message"] = msg
		default:
			return "action must be send, list_queue, withdraw, or replace", true
		}

	case "orbit_read_child":
		childID := strArg(args, "child_task_id", "childTaskId")
		if childID == "" {
			return "child_task_id is required", true
		}
		action = "read"
		payload = map[string]any{
			"childTaskId": childID,
		}
		if n, ok := intArg(args, "limit"); ok && n > 0 {
			payload["limit"] = n
		}

	case "orbit_cancel_child":
		childID := strArg(args, "child_task_id", "childTaskId")
		if childID == "" {
			return "child_task_id is required", true
		}
		action = "cancel"
		payload = map[string]any{
			"childTaskId": childID,
		}
		if v := strArg(args, "reason"); v != "" {
			payload["reason"] = v
		}

	case "orbit_board_read":
		action = "board-read"
		payload = map[string]any{}
		if n, ok := intArg(args, "before_seq", "beforeSeq"); ok && n > 0 {
			payload["beforeSeq"] = n
		}
		if n, ok := intArg(args, "limit"); ok && n > 0 {
			payload["limit"] = n
		}

	case "orbit_board_post":
		body := strArg(args, "body", "message")
		if body == "" {
			return "body is required", true
		}
		action = "board-post"
		payload = map[string]any{
			"body": body,
		}
		if v := strArg(args, "target_mention", "targetMention", "target"); v != "" {
			payload["targetMention"] = v
		}
		if v, ok := boolArg(args, "pinned"); ok && v {
			payload["pinned"] = true
		}

	case "bus_say":
		to := strArg(args, "to")
		body := strArg(args, "body")
		if to == "" || body == "" {
			return "to and body are required", true
		}
		action = "bus-say"
		payload = map[string]any{
			"to":   to,
			"body": body,
		}
		if end, _ := boolArg(args, "end"); end {
			if to != "user" {
				return "end requires to=user", true
			}
			payload["end"] = true
		}
		if v := strArg(args, "reply_to", "replyTo"); v != "" {
			payload["reply_to"] = v
		}
		if v := strArg(args, "priority"); v != "" {
			payload["priority"] = v
		}
		if v := strArg(args, "idempotency_key", "idempotencyKey"); v != "" {
			payload["idempotency_key"] = v
		}
		if v, ok := boolArg(args, "wake"); ok {
			payload["wake"] = v
		}
		if cc := claimCheckArg(args, "claim_check", "claimCheck"); len(cc) > 0 {
			payload["claim_check"] = cc
		}

	case "bus_read":
		action = "bus-read"
		payload = map[string]any{"defer_ack": true}
		if n, ok := intArg(args, "limit"); ok && n > 0 {
			payload["limit"] = n
		}
		if v, ok := boolArg(args, "include_read", "includeRead"); ok {
			payload["include_read"] = v
		}
		if v := strArg(args, "msg_id", "msgId"); v != "" {
			payload["msg_id"] = v
		}

	case "bus_news":
		action = "bus-news"
		payload = map[string]any{}
		if v := strArg(args, "topic_id", "topicId"); v != "" {
			payload["topic_id"] = v
		}
		if n, ok := intArg(args, "limit"); ok && n > 0 {
			payload["limit"] = n
		}
		if v, ok := boolArg(args, "peek"); ok {
			payload["peek"] = v
		}

	case "bus_subscribe":
		act := strArg(args, "action")
		if act == "" {
			return "action is required", true
		}
		action = "bus-subscribe"
		payload = map[string]any{"action": act}
		if v := strArg(args, "topic_id", "topicId"); v != "" {
			payload["topic_id"] = v
		}
		if v := strArg(args, "topic_kind", "topicKind"); v != "" {
			payload["topic_kind"] = v
		}
		if v := strArg(args, "feed_url", "feedUrl"); v != "" {
			payload["feed_url"] = v
		}
		if n, ok := intArg(args, "poll_interval_sec", "pollIntervalSec"); ok && n > 0 {
			payload["poll_interval_sec"] = n
		}
		if v := strArg(args, "wake_mode", "wakeMode"); v != "" {
			payload["wake_mode"] = v
		}
		if v := strArg(args, "wake_filter", "wakeFilter"); v != "" {
			payload["wake_filter"] = v
		}
		if v := strArg(args, "title"); v != "" {
			payload["title"] = v
		}
		if v := strArg(args, "summary"); v != "" {
			payload["summary"] = v
		}
		if v := strArg(args, "url"); v != "" {
			payload["url"] = v
		}
		if v := strArg(args, "severity"); v != "" {
			payload["severity"] = v
		}
		if v := strArg(args, "dedup_key", "dedupKey"); v != "" {
			payload["dedup_key"] = v
		}

	case "bus_schedule":
		act := strArg(args, "action")
		if act == "" {
			return "action is required", true
		}
		action = "bus-schedule"
		payload = map[string]any{"action": act}
		if v := strArg(args, "schedule_id", "scheduleId"); v != "" {
			payload["schedule_id"] = v
		}
		if v := strArg(args, "target_kind", "targetKind"); v != "" {
			payload["target_kind"] = v
		}
		if v := strArg(args, "target_id", "targetId"); v != "" {
			payload["target_id"] = v
		}
		if v := strArg(args, "rule_kind", "ruleKind"); v != "" {
			payload["rule_kind"] = v
		}
		if n, ok := intArg(args, "delay_sec", "delaySec"); ok {
			payload["delay_sec"] = n
		}
		if v := strArg(args, "run_at", "runAt"); v != "" {
			payload["run_at"] = v
		}
		if n, ok := intArg(args, "interval_sec", "intervalSec"); ok && n > 0 {
			payload["interval_sec"] = n
		}
		if v := strArg(args, "cron_expr", "cronExpr"); v != "" {
			payload["cron_expr"] = v
		}
		if v := strArg(args, "timezone"); v != "" {
			payload["timezone"] = v
		}
		if v := strArg(args, "priority"); v != "" {
			payload["priority"] = v
		}
		if v := strArg(args, "title"); v != "" {
			payload["title"] = v
		}
		if v := strArg(args, "body"); v != "" {
			payload["body"] = v
		}
		if metaObj, ok := args["meta"].(map[string]any); ok && len(metaObj) > 0 {
			payload["meta"] = metaObj
		}
		if n, ok := intArg(args, "max_runs", "maxRuns"); ok && n > 0 {
			payload["max_runs"] = n
		}
		if v := strArg(args, "idempotency_key", "idempotencyKey"); v != "" {
			payload["idempotency_key"] = v
		}

	default:
		return fmt.Sprintf("unknown tool %q", name), true
	}

	raw, err := s.backend.CallDelegate(ctx, action, payload)
	if err != nil {
		fmt.Fprintf(s.stderr, "h8o mcp-serve: tool %s error: %v\n", name, err)
		return err.Error(), true
	}
	return string(bytes.TrimSpace(raw)), false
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

func strSliceArg(m map[string]any, keys ...string) []string {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case []string:
			var out []string
			for _, s := range v {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
			if len(out) > 0 {
				return out
			}
		case []any:
			var out []string
			for _, item := range v {
				if s, ok := item.(string); ok {
					if t := strings.TrimSpace(s); t != "" {
						out = append(out, t)
					}
				}
			}
			if len(out) > 0 {
				return out
			}
		}
	}
	return nil
}

func normalizeReviewGateMap(m map[string]any) map[string]any {
	out := map[string]any{}
	if v := strArg(m, "adapter"); v != "" {
		out["adapter"] = v
	}
	if v := strArg(m, "model"); v != "" {
		out["model"] = v
	}
	if v := strArg(m, "effort", "thought_level"); v != "" {
		out["effort"] = v
	}
	if v := strArg(m, "rubric"); v != "" {
		out["rubric"] = v
	}
	if n, ok := intArg(m, "max_rounds", "maxRounds"); ok && n > 0 {
		out["maxRounds"] = n
	}
	if allowed := strSliceArg(m, "allowed_files", "allowedFiles"); len(allowed) > 0 {
		out["allowedFiles"] = allowed
	}
	if closed := strSliceArg(m, "closed_decisions", "closedDecisions"); len(closed) > 0 {
		out["closedDecisions"] = closed
	}
	if arbRaw, ok := m["arbiter"]; ok && arbRaw != nil {
		if arbMap, ok := arbRaw.(map[string]any); ok {
			arbOut := map[string]any{}
			if v, ok := boolArg(arbMap, "disabled"); ok && v {
				arbOut["disabled"] = true
			}
			if v := strArg(arbMap, "adapter"); v != "" {
				arbOut["adapter"] = v
			}
			if v := strArg(arbMap, "model"); v != "" {
				arbOut["model"] = v
			}
			if v := strArg(arbMap, "effort", "thought_level"); v != "" {
				arbOut["effort"] = v
			}
			if len(arbOut) > 0 {
				out["arbiter"] = arbOut
			}
		}
	}
	return out
}

func claimCheckArg(m map[string]any, keys ...string) map[string]any {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case map[string]any:
			if len(v) > 0 {
				return v
			}
		case string:
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				continue
			}
			if strings.HasPrefix(trimmed, "{") {
				var parsed map[string]any
				if json.Unmarshal([]byte(trimmed), &parsed) == nil && len(parsed) > 0 {
					return parsed
				}
			}
			return map[string]any{"ref": trimmed}
		}
	}
	return nil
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
		// Content-Length header framing fallback with strict header and body size caps.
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
			// Drain remaining headers until blank line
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
		header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(data))
		data = append([]byte(header), data...)
	} else {
		data = append(data, '\n')
	}
	n, err := w.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}
