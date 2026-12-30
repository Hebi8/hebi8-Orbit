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
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	defaultProtocolVersion = "2024-11-05"
	serverName             = "orbit"
	serverVersion          = "0.3.2"
	maxHeaderBytes         = 16 * 1024
	maxFrameBytes          = 4 * 1024 * 1024
	defaultDelegateTimeout = 30 * time.Second
	maxBusReadWaitMs       = 60000

	ProfileTop      = "top"
	ProfileChild    = "child"
	ProfileReviewer = "reviewer"
	ProfilePA       = "pa"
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
			Timeout:   defaultDelegateTimeout,
		},
	}
}

func clampBusReadWaitMs(ms int) int {
	if ms <= 0 {
		return 0
	}
	if ms > maxBusReadWaitMs {
		return maxBusReadWaitMs
	}
	return ms
}

func extractBusReadWaitMs(action string, bodyBytes []byte) int {
	if action != "bus-read" || len(bodyBytes) == 0 {
		return 0
	}
	var p struct {
		WaitMs int `json:"wait_ms"`
	}
	if json.Unmarshal(bodyBytes, &p) != nil {
		return 0
	}
	return clampBusReadWaitMs(p.WaitMs)
}

// CallDelegate posts payload to /delegate/<action> on the Runner Unix socket.
func (b *SocketBackend) CallDelegate(ctx context.Context, action string, payload map[string]any) ([]byte, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	return b.CallDelegateJSON(ctx, action, payload)
}

// CallDelegateJSON posts any JSON-serializable payload to /delegate/<action> on the Runner Unix socket.
func (b *SocketBackend) CallDelegateJSON(ctx context.Context, action string, payload any) ([]byte, error) {
	if strings.TrimSpace(b.SockPath) == "" {
		return nil, errors.New("ORBIT_RUNNER_SOCK is not set")
	}
	tok := strings.TrimSpace(b.DelegateToken)
	if tok == "" && action != "bus-hook-check" && action != "whoami" && action != "context-goal" {
		return nil, errors.New("ORBIT_DELEGATE_TOKEN is not set")
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	client := b.HTTPClient
	reqCtx := ctx
	var cancel context.CancelFunc
	if waitMs := extractBusReadWaitMs(action, bodyBytes); waitMs > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, defaultDelegateTimeout+time.Duration(waitMs)*time.Millisecond)
		defer cancel()
		if client != nil {
			cloned := *client
			cloned.Timeout = 0
			client = &cloned
		} else {
			client = &http.Client{}
		}
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://orbit-runner/delegate/"+action, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok != "" {
		req.Header.Set("X-Orbit-Delegate-Token", tok)
	}

	resp, err := client.Do(req)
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

// Server implements a lightweight JSON-RPC 2.0 stdio MCP server exposing Orbit
// sub-session and session bus tools scoped by profile.
type Server struct {
	backend DelegateBackend
	profile string
	stderr  io.Writer
}

// New creates a new Orbit MCP stdio server using the full top-level tool profile.
func New(backend DelegateBackend, stderr io.Writer) *Server {
	return NewWithProfile(backend, ProfileTop, stderr)
}

// NewWithProfile creates a new Orbit MCP stdio server scoped to the requested profile.
func NewWithProfile(backend DelegateBackend, profile string, stderr io.Writer) *Server {
	if stderr == nil {
		stderr = io.Discard
	}
	return &Server{
		backend: backend,
		profile: NormalizeProfile(profile),
		stderr:  stderr,
	}
}

// NormalizeProfile canonicalizes profile names; empty or unknown values default to ProfileTop.
func NormalizeProfile(profile string) string {
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case ProfileChild:
		return ProfileChild
	case ProfileReviewer:
		return ProfileReviewer
	case ProfilePA:
		return ProfilePA
	default:
		return ProfileTop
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
	Meta        map[string]any      `json:"_meta,omitempty"`
}

var profileAllowedTools = map[string]map[string]bool{
	ProfileTop: {
		"orbit_spawn_child":   true,
		"orbit_list_children": true,
		"orbit_send_child":    true,
		"orbit_read_child":    true,
		"orbit_cancel_child":  true,
		"bus_say":             true,
		"bus_read":            true,
		"bus_news":            true,
		"bus_subscribe":       true,
		"bus_schedule":        true,
	},
	ProfileChild: {
		"orbit_list_children": true,
		"orbit_send_child":    true,
		"orbit_read_child":    true,
		"bus_say":             true,
		"bus_read":            true,
	},
	ProfileReviewer: {
		"orbit_list_children": true,
		"orbit_read_child":    true,
		"bus_say":             true,
		"bus_read":            true,
	},
	ProfilePA: {
		"orbit_spawn_child":   true,
		"orbit_list_children": true,
		"orbit_send_child":    true,
		"orbit_read_child":    true,
		"orbit_cancel_child":  true,
		"bus_say":             true,
		"bus_read":            true,
		"bus_news":            true,
		"bus_subscribe":       true,
		"bus_schedule":        true,
	},
}

func isKnownTool(name string) bool {
	return profileAllowedTools[ProfileTop][name]
}

func isToolAllowedInProfile(profile, name string) bool {
	return profileAllowedTools[NormalizeProfile(profile)][name]
}

// ToolDefinitions returns the built-in 9-tool catalog exposed by h8o mcp-serve
// (5 Orbit sub-session tools + 4 Session Bus tools). `bus_schedule` remains a hidden execution alias.
func ToolDefinitions() []mcpToolDef {
	return ToolDefinitionsForProfile(ProfileTop)
}

// ToolDefinitionsForProfile returns the tools allowed for profile in canonical order.
func ToolDefinitionsForProfile(profile string) []mcpToolDef {
	norm := NormalizeProfile(profile)
	all := allToolDefinitions(norm)
	if norm == ProfileTop {
		return all
	}
	allowed := profileAllowedTools[norm]
	out := make([]mcpToolDef, 0, len(allowed))
	for _, def := range all {
		if allowed[def.Name] {
			out = append(out, def)
		}
	}
	return out
}

func allToolDefinitions(profile string) []mcpToolDef {
	readOnly := func() *mcpToolAnnotations {
		return &mcpToolAnnotations{ReadOnlyHint: true, DestructiveHint: false, OpenWorldHint: false}
	}
	coord := func() *mcpToolAnnotations {
		return &mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: false}
	}
	alwaysLoadMeta := func() map[string]any {
		return map[string]any{"antigravity/alwaysLoad": true}
	}
	isTopOrPA := profile == ProfileTop || profile == ProfilePA
	topOrPAAlwaysLoad := func() map[string]any {
		if isTopOrPA {
			return alwaysLoadMeta()
		}
		return nil
	}
	busSayDef := mcpToolDef{
		Name:        "bus_say",
		Description: "Send a live message without ending your turn: to=\"user\" (short 1-3 sentence Say bubble via body, a burst of 2-5 short IM-style bubbles via items=[\"short point 1\", \"short point 2\", ...], OR a mid-turn/Voice full-width Detail block via detail—never bundle body/items + long detail together; stream concluding Text Mode Detail as final Markdown instead), \"@parent\", \"@root\" (urgent leaf escalation), an authorized taskId, or fanout selector (@all/@alls/@proj:<id>/@tag:<tag>).",
		Annotations: coord(),
		Meta:        alwaysLoadMeta(),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"to":              map[string]any{"type": "string", "description": "Target: user, @parent, @root, taskId, or fanout selector"},
				"end":             map[string]any{"type": "boolean", "description": "Mark a concluding to=\"user\" bus_say reply as the turn's final answer (when items is set, marks only the final bubble; folds trailing model epilogue and prevents Voice Mode TTS self-preemption); omit on upfront/mid-turn updates when concluding Detail will stream natively at turn end"},
				"body":            map[string]any{"type": "string", "description": "Short conversational chat bubble (1-3 natural sentences for upfront framing in parallel with first tools, mid-turn pivots, short answers, or Voice Mode TTS; if combined with items, sent as the leading bubble). When sharing 2-5 brief points/updates, prefer items=[\"...\", \"...\"] over one dense bubble. Never bundle with long detail or prepend as a redundant summary before Detail; omit when sending items or a detail-only block for to=\"user\"."},
				"items":           map[string]any{"type": "array", "maxItems": MaxBusSayItems, "items": map[string]any{"type": "string"}, "description": "Optional list of short conversational Say bubbles (to=\"user\" only, max 8 non-empty items, not combined with edit_of or detail) delivered sequentially as independent chat bubbles; prefer items=[\"short point 1\", \"short point 2\", ...] when sharing 2-5 brief points or status beats naturally like IM."},
				"detail":          map[string]any{"type": "string", "description": "Optional full-width Detail block (to=\"user\" only; omit body to send detail-only) for mid-turn visual blocks while work continues or Voice Mode visual companions sent separately AFTER spoken bus_say(body=...). In Text Mode, stream concluding tables, code, breakdowns, mermaid diagrams, orbit-ui controls (valid NDJSON types: seg|switch|checks|slider|input|metric|action; optional hover info supporting ~~old~~ → new; default multi-choice/commentable panels to mode=\"async\" + trailing {\"type\":\"action\",\"label\":\"...\",\"mode\":\"sync\"} instead of host blocking ask_question dialogs), or orbit-html surfaces directly as final Markdown at turn end instead of wrapping in bus_say."},
				"edit_of":         map[string]any{"type": "string", "description": "Optional event_id (evt_...) of an earlier to=\"user\" bus_say message in this session, reserved strictly for factual corrections preserving ~~strikethrough~~ → verified fact (post a new bus_say for progress or replies after a new user message; omit detail to keep prior detail, pass \"\" to clear)"},
				"spoken":          map[string]any{"type": "string", "description": "Optional TTS spoken script (to=user only; set in Voice Mode when spoken language differs from written body, e.g. Japanese spoken line with Chinese body)"},
				"reply_to":        map[string]any{"type": "string", "description": "Optional msg_id being replied to"},
				"priority":        map[string]any{"type": "string", "enum": []string{"normal", "urgent"}, "description": "Priority (default normal)"},
				"idempotency_key": map[string]any{"type": "string", "description": "Deduplication key"},
				"wake":            map[string]any{"type": "boolean", "description": "Wake idle targets on fanout (default false)"},
				"claim_check":     map[string]any{"type": "object", "description": "Claim Check pointer (delivery_id, blob_sha256, artifact_path, ref, uri)"},
			},
			"required": []string{"to"},
		},
	}
	if !isTopOrPA {
		busSayDef = mcpToolDef{
			Name:        "bus_say",
			Description: "Send a live message without ending your turn: \"@parent\" (parent session), \"@root\" (urgent leaf escalation), or an authorized sibling taskId.",
			Annotations: coord(),
			Meta:        alwaysLoadMeta(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"to":              map[string]any{"type": "string", "description": "Target: @parent, @root, or authorized sibling taskId"},
					"body":            map[string]any{"type": "string", "description": "Message body"},
					"reply_to":        map[string]any{"type": "string", "description": "Optional msg_id being replied to"},
					"priority":        map[string]any{"type": "string", "enum": []string{"normal", "urgent"}, "description": "Priority (default normal)"},
					"idempotency_key": map[string]any{"type": "string", "description": "Deduplication key"},
					"claim_check":     map[string]any{"type": "object", "description": "Claim Check pointer (delivery_id, blob_sha256, artifact_path, ref, uri)"},
				},
				"required": []string{"to", "body"},
			},
		}
	}
	busReadProps := map[string]any{
		"limit":        map[string]any{"type": "integer", "description": "Max messages (default 20, max 100)"},
		"include_read": map[string]any{"type": "boolean", "description": "Include read messages (default false)"},
		"msg_id":       map[string]any{"type": "string", "description": "Fetch exact message ID full body"},
	}
	if isTopOrPA {
		busReadProps["wait_ms"] = map[string]any{"type": "integer", "description": "Optional bounded standby wait in ms (0..60000) when mailbox is currently empty; e.g. 45000 in Voice Mode or 20000 after a short concluding bus_say(end=true) Q&A turn (skip when delivering file edits, concluding native Detail reports, or orbit-ui panels)"}
	}
	adapterEnum := make([]string, len(protocol.AllSessionAdapters))
	for i, a := range protocol.AllSessionAdapters {
		adapterEnum[i] = string(a)
	}
	return []mcpToolDef{
		{
			Name:        "orbit_spawn_child",
			Description: "Spawn an observable Orbit child session from this top-level parent session (parent depth = 0 -> child depth = 1; child sessions cannot spawn grandchildren). Results auto-deliver to parent.",
			Annotations: coord(),
			Meta:        topOrPAAlwaysLoad(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"goal":          map[string]any{"type": "string", "description": "Child goal and acceptance criteria"},
					"title":         map[string]any{"type": "string", "description": "Short title"},
					"role":          map[string]any{"type": "string", "description": "Role label (e.g. worker, reviewer, researcher)"},
					"project_id":    map[string]any{"type": "string", "description": "Target project ID (default: parent project)"},
					"machine_id":    map[string]any{"type": "string", "description": "Target machine ID"},
					"adapter":       map[string]any{"type": "string", "enum": adapterEnum, "description": "Agent adapter"},
					"model":         map[string]any{"type": "string", "description": "Model override"},
					"effort":        map[string]any{"type": "string", "description": "Thought/effort level"},
					"mode":          map[string]any{"type": "string", "description": "Permission mode (ask|auto|full|yolo)"},
					"use_worktree":  map[string]any{"type": "boolean", "description": "Override Git worktree isolation"},
					"notify_parent": map[string]any{"type": "boolean", "description": "Auto-report completion to parent (default true)"},
					"settle_policy": map[string]any{"type": "string", "enum": []string{"immediate", "barrier"}, "description": "Parent wake policy (default barrier)"},
					"barrier_group": map[string]any{"type": "string", "description": "Fan-in barrier group name"},
					"after_task_id": map[string]any{"type": "string", "description": "Predecessor sibling task ID for serial handoff"},
					"review_gate": map[string]any{
						"type":        "object",
						"description": "Bounded Worker <-> Reviewer gate with optional 1-shot Arbiter",
						"properties": map[string]any{
							"adapter":          map[string]any{"type": "string", "enum": adapterEnum},
							"model":            map[string]any{"type": "string"},
							"effort":           map[string]any{"type": "string"},
							"rubric":           map[string]any{"type": "string"},
							"max_rounds":       map[string]any{"type": "integer", "description": "Max revision rounds (default 2, max 3)"},
							"allowed_files":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Allowed file paths/globs"},
							"closed_decisions": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Immutable non-goals Reviewer must not challenge"},
							"arbiter": map[string]any{
								"type":        "object",
								"description": "Optional 1-shot 3rd-party Arbiter",
								"properties": map[string]any{
									"disabled": map[string]any{"type": "boolean"},
									"adapter":  map[string]any{"type": "string", "enum": adapterEnum},
									"model":    map[string]any{"type": "string"},
									"effort":   map[string]any{"type": "string"},
								},
							},
						},
					},
					"tags": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Routing tags"},
				},
				"required": []string{"goal"},
			},
		},
		{
			Name:        "orbit_list_children",
			Description: "List direct child sessions (from parent) or same-parent sibling sessions (from child).",
			Annotations: readOnly(),
			Meta:        topOrPAAlwaysLoad(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"include_archived": map[string]any{"type": "boolean", "description": "Include archived sessions"},
					"include_targets":  map[string]any{"type": "boolean", "description": "Include available machines and projects (parent only)"},
				},
			},
		},
		{
			Name:        "orbit_send_child",
			Description: "Send a follow-up to a child or same-parent sibling session, or manage its pending queue.",
			Annotations: coord(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"child_task_id": map[string]any{"type": "string", "description": "Target child or sibling task ID"},
					"action":        map[string]any{"type": "string", "enum": []string{"send", "list_queue", "withdraw", "replace"}, "description": "Operation (default send)"},
					"input_id":      map[string]any{"type": "string", "description": "Queued input ID (for withdraw/replace)"},
					"message":       map[string]any{"type": "string", "description": "Message body (for send/replace)"},
					"mode":          map[string]any{"type": "string", "enum": []string{"queue", "steer"}, "description": "Delivery mode for send (default queue)"},
				},
				"required": []string{"child_task_id"},
			},
		},
		{
			Name:        "orbit_read_child",
			Description: "Read compact per-turn transcript and delivery stats of a child or sibling session.",
			Annotations: readOnly(),
			Meta:        topOrPAAlwaysLoad(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"child_task_id": map[string]any{"type": "string", "description": "Target child or sibling task ID"},
					"limit":         map[string]any{"type": "integer", "description": "Max recent turns (default 10)"},
				},
				"required": []string{"child_task_id"},
			},
		},
		{
			Name:        "orbit_cancel_child",
			Description: "Cancel an active attempt on a direct child session (parent sessions only).",
			Annotations: coord(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"child_task_id": map[string]any{"type": "string", "description": "Target direct child task ID"},
					"reason":        map[string]any{"type": "string", "description": "Cancellation reason"},
				},
				"required": []string{"child_task_id"},
			},
		},
		busSayDef,
		{
			Name:        "bus_read",
			Description: "Read unread or recent direct messages from this session mailbox, or fetch one full message by msg_id. Human follow-ups come first; adapt without cancelling the turn. Response may include user_read reflecting the human's latest read status on prior replies.",
			Annotations: readOnly(),
			Meta:        alwaysLoadMeta(),
			InputSchema: map[string]any{
				"type":       "object",
				"properties": busReadProps,
			},
		},
		{
			Name:        "bus_news",
			Description: "Pull incremental subscribed feed items newer than this session's cursor.",
			Annotations: readOnly(),
			Meta:        topOrPAAlwaysLoad(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"topic_id": map[string]any{"type": "string", "description": "Filter by topic_id"},
					"limit":    map[string]any{"type": "integer", "description": "Max items (default 30, max 100)"},
					"peek":     map[string]any{"type": "boolean", "description": "Preview without advancing cursor (default false)"},
				},
			},
		},
		{
			Name:        "bus_subscribe",
			Description: "Subscribe to wakeup events, inspect available sources, or set fallback cron/timers in priority order: (1) Webhook topics (topic_id=\"webhook:<source>\"), (2) RSS/Atom feeds (action=\"add_rss\" or topic_id=\"rss:<id>\"), (3) GitHub repo ETag events (action=\"add_github\" or topic_id=\"github:<owner>/<repo>\" for CI/PR/release), or (4) fallback wall-clock schedules (action=\"cron\", alias \"schedule\" / tool bus_schedule, only when no event stream applies). Set wake_mode=\"match\" or \"always\" to wake this session.",
			Annotations: coord(),
			Meta:        topOrPAAlwaysLoad(),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":            map[string]any{"type": "string", "enum": []string{"list", "subscribe", "add_rss", "add_github", "post_topic", "unsubscribe", "cron"}, "description": "Operation"},
					"topic_id":          map[string]any{"type": "string", "description": "Topic ID (e.g. webhook:<source>, rss:<id>, github:<owner>/<repo>, group:<id>)"},
					"feed_url":          map[string]any{"type": "string", "description": "RSS/Atom URL (for add_rss)"},
					"repo":              map[string]any{"type": "string", "description": "GitHub owner/repo (for add_github)"},
					"events":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "GitHub events: workflow_runs, pulls, releases (for add_github)"},
					"poll_interval_sec": map[string]any{"type": "integer", "description": "RSS poll interval in seconds (>=60, default 900)"},
					"wake_mode":         map[string]any{"type": "string", "enum": []string{"never", "match", "always"}, "description": "Wake behavior (default never; add_github defaults to always—use match with wake_filter for multi-workflow CI/releases)"},
					"wake_filter":       map[string]any{"type": "string", "description": "Keyword or severity:urgent|important,release (for wake_mode=match)"},
					"title":             map[string]any{"type": "string", "description": "Item, source, or reminder title"},
					"summary":           map[string]any{"type": "string", "description": "Item summary (for post_topic)"},
					"dedup_key":         map[string]any{"type": "string", "description": "Deduplication key (for post_topic)"},
					"schedule_id":       map[string]any{"type": "string", "description": "Schedule ID (for unsubscribe/cancel_cron)"},
					"target_kind":       map[string]any{"type": "string", "enum": []string{"direct", "topic"}, "description": "Schedule target kind (default direct)"},
					"target_id":         map[string]any{"type": "string", "description": "Schedule target taskId, @parent, spawn:<projectId>, or topic_id"},
					"rule_kind":         map[string]any{"type": "string", "enum": []string{"once", "interval", "cron"}, "description": "Schedule rule kind (auto-inferred if omitted)"},
					"delay_sec":         map[string]any{"type": "integer", "description": "Delay in seconds (for once schedule)"},
					"run_at":            map[string]any{"type": "string", "description": "RFC3339 timestamp (for once schedule)"},
					"interval_sec":      map[string]any{"type": "integer", "description": "Repeat interval in seconds (for interval schedule)"},
					"cron_expr":         map[string]any{"type": "string", "description": "5-field cron: min hour dom month dow"},
					"timezone":          map[string]any{"type": "string", "description": "IANA timezone (default UTC)"},
					"priority":          map[string]any{"type": "string", "enum": []string{"normal", "urgent"}, "description": "Schedule priority (default normal)"},
					"body":              map[string]any{"type": "string", "description": "Schedule reminder body (for action=cron)"},
					"meta":              map[string]any{"type": "object", "description": "Schedule metadata (e.g. adapter/model/title/tags/machine_id for spawn:<projectId>)"},
					"max_runs":          map[string]any{"type": "integer", "description": "Max runs for recurring schedules"},
				},
				"required": []string{"action"},
			},
		},
	}
}

func isStandbyBusReadRequest(req jsonRPCRequest) bool {
	if req.Method != "tools/call" || len(req.Params) == 0 {
		return false
	}
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if json.Unmarshal(req.Params, &params) != nil || params.Name != "bus_read" {
		return false
	}
	n, ok := intArg(params.Arguments, "wait_ms", "waitMs")
	return ok && clampBusReadWaitMs(n) > 0
}

// ServeStdio reads JSON-RPC 2.0 MCP frames from r and writes responses to w until EOF or ctx cancellation.
// Supports both standard MCP newline-delimited JSON and Content-Length LSP-style framing.
// Standby bus_read(wait_ms>0) requests execute off the read loop so sibling calls (such as bus_say in a
// parallel batch) are never blocked while standby waits; response writes remain strictly serialized and
// always precede 2-phase bus_read ACK confirmation.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()

	var (
		writeMu  sync.Mutex
		errMu    sync.Mutex
		writeErr error
		wg       sync.WaitGroup
	)
	recordWriteErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if writeErr == nil {
			writeErr = err
		}
		errMu.Unlock()
		cancelServe()
	}
	getWriteErr := func() error {
		errMu.Lock()
		defer errMu.Unlock()
		return writeErr
	}
	emitResponse := func(resp jsonRPCResponse, framed bool) error {
		writeMu.Lock()
		wErr := writeFrame(w, resp, framed)
		writeMu.Unlock()
		if wErr != nil {
			return wErr
		}
		if resp.confirm != nil {
			if err := resp.confirm(serveCtx); err != nil {
				fmt.Fprintf(s.stderr, "h8o mcp-serve: bus_read receipt: %v\n", err)
			}
		}
		return nil
	}

	br := bufio.NewReaderSize(r, 1<<20)
	for {
		if err := getWriteErr(); err != nil {
			cancelServe()
			wg.Wait()
			return err
		}
		if err := ctx.Err(); err != nil {
			cancelServe()
			wg.Wait()
			return nil
		}
		payload, framed, err := readFrame(br)
		if errors.Is(err, io.EOF) {
			wg.Wait()
			return getWriteErr()
		}
		if err != nil {
			fmt.Fprintf(s.stderr, "h8o mcp-serve: read frame error: %v\n", err)
			cancelServe()
			wg.Wait()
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
			if wErr := emitResponse(resp, framed); wErr != nil {
				recordWriteErr(wErr)
				wg.Wait()
				return getWriteErr()
			}
			continue
		}

		if isStandbyBusReadRequest(req) {
			reqCopy := req
			framedCopy := framed
			wg.Add(1)
			go func() {
				defer wg.Done()
				resp, hasResp := s.handleRequest(serveCtx, reqCopy)
				if !hasResp {
					return
				}
				if wErr := emitResponse(resp, framedCopy); wErr != nil {
					recordWriteErr(wErr)
				}
			}()
			continue
		}

		resp, hasResp := s.handleRequest(serveCtx, req)
		if !hasResp {
			continue
		}
		if wErr := emitResponse(resp, framed); wErr != nil {
			recordWriteErr(wErr)
			wg.Wait()
			return getWriteErr()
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
				"tools": ToolDefinitionsForProfile(s.profile),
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
	if !isKnownTool(name) {
		return fmt.Sprintf("unknown tool %q", name), true
	}
	profile := NormalizeProfile(s.profile)
	if !isToolAllowedInProfile(profile, name) {
		return fmt.Sprintf("tool %q is not available in MCP profile %q", name, profile), true
	}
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

	case "bus_say":
		to, _ := protocol.CanonicalBusSayReservedTarget(strArg(args, "to"))
		body := strArg(args, "body")
		editOf := strArg(args, "edit_of", "editOf")
		rawDetail, hasDetailKey := args["detail"]
		detailStr, detailIsStr := rawDetail.(string)
		hasExplicitDetail := hasDetailKey && rawDetail != nil && detailIsStr
		detail := ""
		if hasExplicitDetail {
			detail = strings.TrimSpace(detailStr)
		}
		if to == "" {
			return "to is required", true
		}
		if editOf != "" && to != "user" {
			return "edit_of requires to=user", true
		}
		if detail != "" && to != "user" {
			return "detail requires to=user", true
		}
		items, itemsErr := validateAndApplyBusSayItems(to, body, detail, editOf, args)
		if itemsErr != "" {
			return itemsErr, true
		}
		if to == "user" {
			if body == "" && len(items) == 0 && detail == "" {
				return "body or detail is required", true
			}
		} else if body == "" {
			return "to and body are required", true
		}
		action = "bus-say"
		payload = map[string]any{
			"to": to,
		}
		if body != "" {
			payload["body"] = body
		}
		if len(items) > 0 {
			payload["items"] = items
		}
		if detail != "" {
			payload["detail"] = detail
		} else if editOf != "" && hasExplicitDetail {
			payload["detail"] = ""
		}
		if end, _ := boolArg(args, "end"); end {
			if to != "user" {
				return "end requires to=user", true
			}
			payload["end"] = true
		}
		if editOf != "" {
			payload["edit_of"] = editOf
		}
		if v := strArg(args, "spoken"); v != "" && to == "user" {
			payload["spoken"] = v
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
		if n, ok := intArg(args, "wait_ms", "waitMs"); ok {
			if clamped := clampBusReadWaitMs(n); clamped > 0 {
				payload["wait_ms"] = clamped
			}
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
		act := strings.ToLower(strArg(args, "action"))
		if act == "" {
			return "action is required", true
		}
		scheduleID := strArg(args, "schedule_id", "scheduleId")
		topicID := strArg(args, "topic_id", "topicId")
		switch {
		case act == "cron" || act == "schedule" || act == "timer":
			action = "bus-schedule"
			payload = buildBusSchedulePayload("create", args, true)
		case act == "cancel_cron" || act == "cancel_schedule" || act == "cancel" || (act == "unsubscribe" && scheduleID != "" && topicID == ""):
			if scheduleID == "" {
				return "schedule_id is required", true
			}
			action = "bus-schedule"
			payload = map[string]any{
				"action":      "cancel",
				"schedule_id": scheduleID,
			}
		default:
			action = "bus-subscribe"
			payload = map[string]any{"action": act}
			if topicID != "" {
				payload["topic_id"] = topicID
			}
			if v := strArg(args, "topic_kind", "topicKind"); v != "" {
				payload["topic_kind"] = v
			}
			if v := strArg(args, "feed_url", "feedUrl"); v != "" {
				payload["feed_url"] = v
			}
			if v := strArg(args, "repo"); v != "" {
				payload["repo"] = v
			}
			if evs := strSliceArg(args, "events"); len(evs) > 0 {
				payload["events"] = evs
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
		}

	case "bus_schedule":
		act := strArg(args, "action")
		if act == "" {
			return "action is required", true
		}
		action = "bus-schedule"
		payload = buildBusSchedulePayload(act, args, false)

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

func buildBusSchedulePayload(act string, args map[string]any, inferRuleKind bool) map[string]any {
	payload := map[string]any{"action": act}
	if v := strArg(args, "schedule_id", "scheduleId"); v != "" {
		payload["schedule_id"] = v
	}
	if v := strArg(args, "target_kind", "targetKind"); v != "" {
		payload["target_kind"] = v
	}
	if v := strArg(args, "target_id", "targetId"); v != "" {
		payload["target_id"] = v
	}
	ruleKind := strArg(args, "rule_kind", "ruleKind")
	delaySec, hasDelay := intArg(args, "delay_sec", "delaySec")
	runAt := strArg(args, "run_at", "runAt")
	intervalSec, hasInterval := intArg(args, "interval_sec", "intervalSec")
	cronExpr := strArg(args, "cron_expr", "cronExpr")
	if inferRuleKind && ruleKind == "" {
		switch {
		case cronExpr != "":
			ruleKind = "cron"
		case hasInterval && intervalSec > 0:
			ruleKind = "interval"
		case hasDelay || runAt != "":
			ruleKind = "once"
		default:
			ruleKind = "once"
		}
	}
	if ruleKind != "" {
		payload["rule_kind"] = ruleKind
	}
	if hasDelay {
		payload["delay_sec"] = delaySec
	}
	if runAt != "" {
		payload["run_at"] = runAt
	}
	if hasInterval && intervalSec > 0 {
		payload["interval_sec"] = intervalSec
	}
	if cronExpr != "" {
		payload["cron_expr"] = cronExpr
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
	return payload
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
