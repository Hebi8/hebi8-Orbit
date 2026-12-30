package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
	"weak"

	acp "github.com/coder/acp-go-sdk"
)

const (
	maxToolLocations       = 8
	maxToolCommandBytes    = 2048
	maxToolDiffBytes       = 8192
	maxToolDiffLines       = 120
	maxToolOutputBytes     = 6144
	termOutputHeadCap      = 3400
	termOutputTailCap      = 2400
	maxToolReadErrorBytes  = 1024
	maxToolArgsBytes       = 2048
	maxToolArgValueBytes   = 512
	maxDiffLCSMatrixCells  = 1_000_000
	unifiedDiffContextLine = 3
)

type toolLocationItem struct {
	Path          string
	Line, EndLine int
}

type toolDiffStats struct{ Added, Removed int }

type trackedToolDetail struct {
	name, title, status string
	kind                acp.ToolKind
	rawInput            json.RawMessage
	isMCPToolCall       bool
}

// trackedToolCallDetail reads post-merge tool-call fields from ActiveSwarmTracker
// within package runner without expanding ActiveSwarmTracker's exported API.
func trackedToolCallDetail(t *ActiveSwarmTracker, toolCallID string) (trackedToolDetail, bool) {
	if t == nil || toolCallID == "" {
		return trackedToolDetail{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	rec := t.calls[toolCallID]
	if rec == nil {
		return trackedToolDetail{}, false
	}
	return trackedToolDetail{
		name: rec.Name, kind: rec.Kind, title: rec.Title, status: rec.Status,
		rawInput: append(json.RawMessage(nil), rec.RawInput...), isMCPToolCall: rec.IsMCPToolCall,
	}, true
}

type boundedHeadTailBuf struct {
	head, tail string
	omitted    int
	truncated  bool
}

func (b *boundedHeadTailBuf) Append(delta string) {
	if delta == "" {
		return
	}
	if !b.truncated {
		if len(b.head)+len(delta) <= maxToolOutputBytes {
			b.head += delta
			return
		}
		full := b.head + delta
		b.truncated = true
		b.head = truncateUTF8Raw(full, termOutputHeadCap)
		if idx := strings.LastIndexByte(b.head, '\n'); idx > (termOutputHeadCap*7)/10 {
			b.head = b.head[:idx]
		}
		rest := full[len(b.head):]
		tailStart := advanceToRuneStart(rest, max(0, len(rest)-termOutputTailCap))
		b.tail = rest[tailStart:]
		b.omitted = len(full) - len(b.head) - len(b.tail)
		return
	}
	b.tail += delta
	if len(b.tail) > termOutputTailCap {
		drop := advanceToRuneStart(b.tail, len(b.tail)-termOutputTailCap)
		b.omitted += drop
		b.tail = b.tail[drop:]
	}
}

func (b *boundedHeadTailBuf) String() string {
	if !b.truncated {
		if strings.TrimSpace(b.head) == "" {
			return ""
		}
		return b.head
	}
	return fmt.Sprintf("%s\n… (%d bytes truncated) …\n%s", b.head, b.omitted, b.tail)
}

var (
	termOutputMu      sync.Mutex
	termOutputBuckets = map[weak.Pointer[ActiveSwarmTracker]]map[string]*boundedHeadTailBuf{}
)

func deleteTermOutputBucket(wp weak.Pointer[ActiveSwarmTracker]) {
	termOutputMu.Lock()
	delete(termOutputBuckets, wp)
	termOutputMu.Unlock()
}

func appendTermOutputDelta(tracker *ActiveSwarmTracker, toolCallID, delta string, terminal bool) string {
	if tracker == nil || toolCallID == "" {
		return truncateHeadTailUTF8(delta, maxToolOutputBytes)
	}
	wp := weak.Make(tracker)
	termOutputMu.Lock()
	defer func() { termOutputMu.Unlock(); runtime.KeepAlive(tracker) }()
	bucket := termOutputBuckets[wp]
	if delta == "" {
		if terminal && bucket != nil {
			delete(bucket, toolCallID)
			if len(bucket) == 0 {
				delete(termOutputBuckets, wp)
			}
		}
		return ""
	}
	if bucket == nil {
		bucket = map[string]*boundedHeadTailBuf{}
		termOutputBuckets[wp] = bucket
		runtime.AddCleanup(tracker, deleteTermOutputBucket, wp)
	}
	buf := bucket[toolCallID]
	if buf == nil {
		buf = &boundedHeadTailBuf{}
		bucket[toolCallID] = buf
	}
	buf.Append(delta)
	out := buf.String()
	if terminal {
		delete(bucket, toolCallID)
		if len(bucket) == 0 {
			delete(termOutputBuckets, wp)
		}
	}
	return out
}

type toolDetailFrame struct {
	tracker              *ActiveSwarmTracker
	toolCallID           string
	kind, status         string
	locs                 []acp.ToolCallLocation
	content              []acp.ToolCallContent
	meta                 acp.Meta
	inMap                map[string]any
	inValid              bool
	rawOut               json.RawMessage
	outMap               map[string]any
	outValid             bool
	hasLocs, hasContent  bool
	hasRawOut, isInitial bool
	allowTermDelta       bool
}

// enrichToolCallPayload attaches bounded, adapter-normalized detail fields onto an
// initial acp.tool_call event payload (supporting agy, claude-agent-acp, and codex-acp).
func enrichToolCallPayload(evPayload map[string]any, tc *acp.SessionUpdateToolCall, tracker *ActiveSwarmTracker) {
	if evPayload == nil || tc == nil {
		return
	}
	name := ""
	if tc.Name != nil {
		name = *tc.Name
	}
	isMCPMeta, _ := metaBoolFlag(tc.Meta, "is_mcp_tool_call")
	rawInMap, rawInValid := decodeJSONObject(tc.RawInput)
	rawOutMap, rawOutValid := decodeJSONObject(tc.RawOutput)
	status := strings.ToLower(strings.TrimSpace(string(tc.Status)))
	kind := classifyNormalizedToolKind(tc.Kind, name, tc.Title, rawInMap, isMCPMeta)
	evPayload["kind"] = kind

	applyNormalizedToolFields(evPayload, toolDetailFrame{
		tracker: tracker, toolCallID: string(tc.ToolCallId), kind: kind, status: status,
		locs: tc.Locations, content: tc.Content, meta: tc.Meta,
		inMap: rawInMap, inValid: rawInValid, rawOut: tc.RawOutput, outMap: rawOutMap, outValid: rawOutValid,
		hasLocs: true, hasContent: true, hasRawOut: true, isInitial: true, allowTermDelta: kind != "read",
	})
}

// enrichToolCallUpdatePayload attaches ONLY fields patched in an acp.tool_call_update frame.
func enrichToolCallUpdatePayload(evPayload map[string]any, tu *acp.SessionToolCallUpdate, tracker *ActiveSwarmTracker) {
	if evPayload == nil || tu == nil {
		return
	}
	id := string(tu.ToolCallId)
	tracked, found := trackedToolCallDetail(tracker, id)
	metaPatch, hasMetaPatch := tu.Meta.Value()
	if !found {
		tracked.kind, _ = tu.Kind.Value()
		tracked.name, _ = tu.Name.Value()
		tracked.title, _ = tu.Title.Value()
		if st, ok := tu.Status.Value(); ok {
			tracked.status = string(st)
		}
		tracked.isMCPToolCall, _ = metaBoolFlag(metaPatch, "is_mcp_tool_call")
	}

	rawInPatch, hasRawInPatch := tu.RawInput.Value()
	var patchInMap map[string]any
	var patchInValid bool
	if hasRawInPatch {
		patchInMap, patchInValid = decodeJSONObject(rawInPatch)
	}
	kindInMap := patchInMap
	if kindInMap == nil {
		kindInMap, _ = decodeJSONObject(tracked.rawInput)
	}
	effKind := classifyNormalizedToolKind(tracked.kind, tracked.name, tracked.title, kindInMap, tracked.isMCPToolCall)
	hasReliableKind := tracked.kind != "" || strings.TrimSpace(tracked.title) != "" || len(kindInMap) > 0 ||
		tracked.isMCPToolCall || (strings.TrimSpace(tracked.name) != "" && !isAmbiguousExecWrapperName(tracked.name))
	_, hasKind := tu.Kind.Value()
	_, hasName := tu.Name.Value()
	_, hasTitle := tu.Title.Value()
	_, metaHasMCP := metaBoolFlag(metaPatch, "is_mcp_tool_call")
	if hasReliableKind && (hasKind || hasName || hasTitle || (hasMetaPatch && metaHasMCP) || patchInValid) {
		evPayload["kind"] = effKind
	}

	locsPatch, hasLocs := tu.Locations.Value()
	contentPatch, hasContent := tu.Content.Value()
	rawOutPatch, hasRawOut := tu.RawOutput.Value()
	hasNonEmptyOut := hasRawOut && len(bytes.TrimSpace(rawOutPatch)) > 0
	var patchOutMap map[string]any
	var patchOutValid bool
	if hasNonEmptyOut {
		patchOutMap, patchOutValid = decodeJSONObject(rawOutPatch)
	}
	_, hasMetaExit := decodeJSONObject(metaPatch["terminal_exit"])
	applyNormalizedToolFields(evPayload, toolDetailFrame{
		tracker: tracker, toolCallID: id, kind: effKind, status: strings.ToLower(strings.TrimSpace(tracked.status)),
		locs: locsPatch, content: contentPatch, meta: metaPatch,
		inMap: patchInMap, inValid: patchInValid, rawOut: rawOutPatch, outMap: patchOutMap, outValid: patchOutValid,
		hasLocs: hasLocs, hasContent: hasContent, hasRawOut: hasNonEmptyOut,
		allowTermDelta: effKind != "read" && (hasReliableKind || hasMetaExit),
	})
}

func applyNormalizedToolFields(evPayload map[string]any, f toolDetailFrame) {
	isTerminal := f.status == string(acp.ToolCallStatusCompleted) || f.status == string(acp.ToolCallStatusFailed)
	hasDiffContent := hasContentDiffs(f.content)
	if f.hasLocs || f.inValid || hasDiffContent {
		if extracted := extractToolLocations(f.locs, f.content, f.inMap); len(extracted) > 0 {
			evPayload["locations"] = toolLocationsToAny(extracted)
		}
	}
	if f.inValid {
		if cmd := extractToolCommand(f.inMap); cmd != "" {
			evPayload["command"] = cmd
		}
	}
	if ec, ok := extractToolExitCode(f.outMap); f.outValid && ok {
		evPayload["exitCode"] = ec
	} else if ec, ok := extractMetaTerminalExitCode(f.meta); ok {
		evPayload["exitCode"] = ec
	}
	if hasDiffContent || f.inValid {
		if diffStr, stats, hasDiff := extractToolDiff(f.content, f.inMap, f.kind); hasDiff {
			if diffStr != "" {
				evPayload["diff"] = diffStr
			}
			if stats.Added > 0 || stats.Removed > 0 {
				evPayload["diffStats"] = map[string]any{"added": stats.Added, "removed": stats.Removed}
			}
		}
	}
	metaDelta, hasMetaDelta := extractMetaTerminalDelta(f.meta)
	if f.kind == "read" {
		if isTerminal {
			appendTermOutputDelta(f.tracker, f.toolCallID, "", true)
		}
		if f.status == string(acp.ToolCallStatusFailed) {
			raw := collectToolOutputText(f.content, f.rawOut, f.outMap, f.outValid)
			if raw == "" && hasMetaDelta {
				raw = strings.TrimSpace(metaDelta)
			}
			if raw != "" {
				evPayload["output"] = truncateUTF8(raw, maxToolReadErrorBytes, "…")
			}
		}
	} else {
		var mergedDelta, out string
		if f.allowTermDelta && (hasMetaDelta || isTerminal) {
			mergedDelta = appendTermOutputDelta(f.tracker, f.toolCallID, metaDelta, isTerminal)
		} else if isTerminal {
			appendTermOutputDelta(f.tracker, f.toolCallID, "", true)
		}
		if f.hasContent || f.hasRawOut {
			out = truncateHeadTailUTF8(collectToolOutputText(f.content, f.rawOut, f.outMap, f.outValid), maxToolOutputBytes)
		}
		if out == "" {
			out = mergedDelta
		}
		if out != "" {
			evPayload["output"] = out
		}
	}
	if f.inValid {
		_, hasLocs := evPayload["locations"]
		if args := extractToolArgs(f.inMap, f.kind, (f.isInitial && len(f.locs) > 0) || hasLocs); args != "" {
			evPayload["args"] = args
		}
	}
}

func extractMetaTerminalDelta(meta acp.Meta) (string, bool) {
	for _, key := range []string{"terminal_output_delta", "terminal_output"} {
		if m, ok := decodeJSONObject(meta[key]); ok {
			if data, ok := getMapRawStringAny(m, "data", "output", "text"); ok && data != "" {
				return data, true
			}
		}
	}
	return "", false
}

func extractMetaTerminalExitCode(meta acp.Meta) (int, bool) {
	if m, ok := decodeJSONObject(meta["terminal_exit"]); ok {
		return getMapIntAny(m, "exit_code", "exitCode", "code")
	}
	return 0, false
}

func hasContentDiffs(content []acp.ToolCallContent) bool {
	for _, c := range content {
		if c.Diff != nil {
			return true
		}
	}
	return false
}

func decodeJSONObject(raw json.RawMessage) (map[string]any, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, false
	}
	var m map[string]any
	if json.Unmarshal(trimmed, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

var collabToolNames = map[string]bool{
	"orbit_spawn_child": true, "orbit_send_child": true, "orbit_list_children": true,
	"orbit_read_child": true, "orbit_cancel_child": true, "swarm": true, "invoke_subagent": true,
	"manage_subagents": true, "send_message": true, "post_message": true, "board_post": true,
	"read_board": true, "agent": true, "task": true,
}

func isCollabToolName(lower string) bool {
	if collabToolNames[lower] {
		return true
	}
	for _, suf := range []string{"_orbit_spawn_child", "_orbit_send_child", "_orbit_list_children", "_orbit_read_child", "_orbit_cancel_child", "_invoke_subagent", "_manage_subagents"} {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	return false
}

func unwrapMCPToolIdentity(name string, inMap map[string]any, isMCPMeta bool) (bool, string) {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch {
	case lower == "call_mcp_tool":
		return true, strings.ToLower(getMapStringAny(inMap, "ToolName", "toolName", "tool_name"))
	case strings.HasPrefix(lower, "mcp__"):
		if parts := strings.Split(lower, "__"); len(parts) >= 3 {
			return true, parts[len(parts)-1]
		}
		return true, ""
	case strings.HasPrefix(lower, "mcp_"):
		rest := strings.TrimPrefix(lower, "mcp_")
		if _, after, ok := strings.Cut(rest, "_"); ok && after != "" {
			return true, after
		}
		return true, rest
	case strings.HasPrefix(lower, "bus_"), strings.HasPrefix(lower, "orbit_"),
		strings.HasPrefix(lower, "h8s_"), strings.HasPrefix(lower, "h8c_"):
		return true, lower
	case isMCPMeta:
		if lower != "" {
			if idx := strings.LastIndexAny(lower, ":/"); idx >= 0 && idx+1 < len(lower) {
				return true, lower[idx+1:]
			}
			return true, lower
		}
		return true, strings.ToLower(getMapStringAny(inMap, "tool", "ToolName", "toolName", "tool_name"))
	case lower == "" && inMap != nil:
		if getMapString(inMap, "server") != "" && getMapString(inMap, "tool") != "" {
			return true, strings.ToLower(getMapString(inMap, "tool"))
		}
		if getMapStringAny(inMap, "ServerName", "serverName") != "" && getMapStringAny(inMap, "ToolName", "toolName") != "" {
			return true, strings.ToLower(getMapStringAny(inMap, "ToolName", "toolName"))
		}
	}
	return false, ""
}

func classifyNormalizedToolKind(acpKind acp.ToolKind, name, title string, inMap map[string]any, isMCPMeta bool) string {
	// Explicit ACP read kind ALWAYS takes precedence so read calls can never be reclassified
	// to "other" via MCP markers and accidentally dump successful file contents into events.
	if acpKind == acp.ToolKindRead {
		return "read"
	}
	nonExecKind := ""
	switch acpKind {
	case acp.ToolKindEdit, acp.ToolKindDelete, acp.ToolKindMove:
		nonExecKind = "edit"
	case acp.ToolKindSearch:
		nonExecKind = "search"
	case acp.ToolKindFetch:
		nonExecKind = "fetch"
	}
	hasCmd := extractToolCommand(inMap) != ""
	if isMCP, inner := unwrapMCPToolIdentity(name, inMap, isMCPMeta); isMCP {
		if isCollabToolName(inner) {
			return "collab"
		}
		if nonExecKind != "" {
			return nonExecKind
		}
		if !hasCmd {
			return "other"
		}
	}
	lowerName := strings.ToLower(strings.TrimSpace(name))
	if idx := strings.LastIndexAny(lowerName, ":/"); idx >= 0 && idx+1 < len(lowerName) {
		lowerName = lowerName[idx+1:]
	}
	if isCollabToolName(lowerName) {
		return "collab"
	}
	if nonExecKind != "" {
		return nonExecKind
	}
	if acpKind == acp.ToolKindExecute || hasCmd {
		return "execute"
	}
	if kind, ok := exactToolKindByName[lowerName]; ok {
		return kind
	}
	if !isAmbiguousExecWrapperName(lowerName) {
		if kind := matchKindRule(lowerName, nameKindRules, false); kind != "" {
			return kind
		}
	}
	lowerTitle := strings.ToLower(strings.TrimSpace(title))
	for _, tok := range []string{"orbit_spawn_child", "orbit_send_child", "invoke_subagent", "swarm", "post_message", "read_board"} {
		if strings.Contains(lowerTitle, tok) {
			return "collab"
		}
	}
	if kind := matchKindRule(lowerTitle, titleKindRules, true); kind != "" {
		return kind
	}
	return "other"
}

// isAmbiguousExecWrapperName reports adapter wrapper names (such as codex-acp's unified
// "exec_command") that wrap read/search/list operations alongside shell commands and
// therefore cannot prove non-read execution without Kind, Title, or RawInput command.
func isAmbiguousExecWrapperName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if idx := strings.LastIndexAny(lower, ":/"); idx >= 0 && idx+1 < len(lower) {
		lower = lower[idx+1:]
	}
	return lower == "exec_command"
}

type kindTokenRule struct {
	kind   string
	tokens []string
}

var (
	exactToolKindByName = map[string]string{
		"read": "read", "read_file": "read", "view_file": "read", "view_file_outline": "read",
		"view_code_item": "read", "open_file": "read", "cat": "read", "read_resource": "read",
		"edit": "edit", "edit_file": "edit", "write": "edit", "write_file": "edit", "write_to_file": "edit",
		"multi_edit": "edit", "replace_file_content": "edit", "multi_replace_file_content": "edit",
		"apply_patch": "edit", "patch": "edit", "create_file": "edit", "delete_file": "edit",
		"notebook_edit": "edit", "notebookedit": "edit",
		"bash": "execute", "shell": "execute", "exec": "execute", "execute": "execute",
		"run_command": "execute", "terminal": "execute", "command": "execute", "command_status": "execute",
		"grep": "search", "grep_search": "search", "search": "search", "find_by_name": "search",
		"find_files": "search", "glob": "search", "list_dir": "search", "list_directory": "search",
		"ls": "search", "ripgrep": "search", "rg": "search", "list_resources": "search",
		"fetch": "fetch", "web_fetch": "fetch", "webfetch": "fetch", "web_search": "fetch",
		"websearch": "fetch", "search_web": "fetch", "read_url_content": "fetch", "browse": "fetch", "http": "fetch",
	}
	nameKindRules = []kindTokenRule{
		{"collab", []string{"spawn", "swarm", "subagent", "board"}},
		{"edit", []string{"edit", "write", "patch", "replace"}},
		{"read", []string{"read", "view_file"}},
		{"search", []string{"grep", "glob", "search", "find", "list_dir"}},
		{"fetch", []string{"fetch", "url", "web", "http"}},
		{"execute", []string{"exec", "shell", "bash", "command", "terminal"}},
	}
	titleKindRules = []kindTokenRule{
		{"read", []string{"read ", "reading ", "view ", "open ", "cat ", "读取 "}},
		{"edit", []string{"edit ", "editing ", "write ", "writing ", "create ", "patch ", "update ", "编辑 ", "修改 "}},
		{"execute", []string{"run ", "running ", "exec ", "shell ", "bash ", "$ "}},
		{"search", []string{"grep ", "search ", "find ", "glob ", "list ", "搜索 "}},
		{"fetch", []string{"fetch ", "browse ", "web ", "http://", "https://"}},
	}
)

func matchKindRule(s string, rules []kindTokenRule, prefixOnly bool) string {
	if s == "" {
		return ""
	}
	for _, r := range rules {
		for _, tok := range r.tokens {
			if (prefixOnly && strings.HasPrefix(s, tok)) || (!prefixOnly && strings.Contains(s, tok)) {
				return r.kind
			}
		}
	}
	return ""
}

func extractToolLocations(acpLocs []acp.ToolCallLocation, content []acp.ToolCallContent, inMap map[string]any) []toolLocationItem {
	var out []toolLocationItem
	add := func(rawPath string, line, endLine int) {
		p := strings.TrimSpace(rawPath)
		if p == "" {
			return
		}
		line = max(0, line)
		if endLine < line {
			endLine = 0
		}
		for i := range out {
			if out[i].Path != p {
				continue
			}
			if (out[i].Line == line && out[i].EndLine == endLine) || (line == 0 && out[i].Line > 0) {
				return
			}
			if out[i].Line == 0 && line > 0 {
				out[i].Line, out[i].EndLine = line, endLine
				return
			}
			if out[i].Line == line && out[i].EndLine == 0 && endLine >= line {
				out[i].EndLine = endLine
				return
			}
		}
		if len(out) < maxToolLocations {
			out = append(out, toolLocationItem{p, line, endLine})
		}
	}
	for _, loc := range acpLocs {
		ln := 0
		if loc.Line != nil && *loc.Line > 0 {
			ln = int(*loc.Line)
		}
		add(loc.Path, ln, 0)
	}
	for _, c := range content {
		if c.Diff != nil {
			add(c.Diff.Path, 0, 0)
		}
	}
	if inMap == nil {
		return out
	}
	line, endLine := extractLineRangeFromInput(inMap)
	if p := getMapStringAny(inMap, "Path", "path", "file_path", "filePath", "target_file", "TargetFile", "AbsolutePath", "absolute_path", "filename", "file"); p != "" {
		add(p, line, endLine)
	}
	for _, p := range append(extractAnyStringSlice(inMap, "paths"), extractAnyStringSlice(inMap, "files")...) {
		add(p, 0, 0)
	}
	if len(out) == 0 {
		for _, p := range extractPatchPaths(getMapStringAny(inMap, "patch", "diff")) {
			add(p, 0, 0)
		}
	}
	return out
}

func extractLineRangeFromInput(inMap map[string]any) (int, int) {
	line, _ := getMapIntAny(inMap, "StartLine", "start_line", "startLine", "line", "Line")
	endLine, _ := getMapIntAny(inMap, "EndLine", "end_line", "endLine")
	if line <= 0 {
		if offset, ok := getMapIntAny(inMap, "offset", "Offset"); ok && offset > 0 {
			line = offset
			if limit, ok := getMapIntAny(inMap, "limit", "Limit"); endLine <= 0 && ok && limit > 0 {
				endLine = offset + limit - 1
			}
		} else {
			line = 0
		}
	}
	if endLine > 0 && (line == 0 || endLine < line) {
		endLine = 0
	}
	return line, endLine
}

func extractPatchPaths(patch string) []string {
	if patch == "" {
		return nil
	}
	var paths []string
	seen := map[string]bool{}
	for _, line := range strings.Split(patch, "\n") {
		for _, pfx := range []string{"*** Update File: ", "*** Add File: ", "*** Delete File: ", "+++ "} {
			if rest, ok := strings.CutPrefix(line, pfx); ok {
				cand := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(rest), "a/"), "b/")
				if cand != "" && cand != "/dev/null" && !seen[cand] {
					seen[cand] = true
					paths = append(paths, cand)
				}
				break
			}
		}
	}
	return paths
}

func toolLocationsToAny(locs []toolLocationItem) []map[string]any {
	out := make([]map[string]any, 0, len(locs))
	for _, loc := range locs {
		item := map[string]any{"path": loc.Path}
		if loc.Line > 0 {
			item["line"] = loc.Line
		}
		if loc.EndLine > 0 && loc.EndLine >= loc.Line {
			item["endLine"] = loc.EndLine
		}
		out = append(out, item)
	}
	return out
}

func extractToolCommand(inMap map[string]any) string {
	for _, key := range []string{"CommandLine", "command_line", "command", "cmd"} {
		if s, ok := inMap[key].(string); ok {
			if cmd := strings.TrimSpace(s); cmd != "" {
				return truncateUTF8(cmd, maxToolCommandBytes, "…")
			}
		} else if parts := extractAnyStringSlice(inMap, key); len(parts) > 0 {
			if cmd := unwrapShellCommandSlice(parts); cmd != "" {
				return truncateUTF8(cmd, maxToolCommandBytes, "…")
			}
		}
	}
	return ""
}

var (
	shellBins      = map[string]bool{"sh": true, "bash": true, "zsh": true, "fish": true, "dash": true, "ash": true, "ksh": true}
	shellExecFlags = map[string]bool{"-c": true, "-lc": true, "-cl": true, "-ic": true, "-ci": true}
)

func unwrapShellCommandSlice(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	base := func(s string) string { return strings.ToLower(filepath.Base(strings.TrimSpace(s))) }
	if len(parts) == 3 && shellBins[base(parts[0])] && shellExecFlags[strings.TrimSpace(parts[1])] {
		return strings.TrimSpace(parts[2])
	}
	if len(parts) == 4 && base(parts[0]) == "env" && shellBins[base(parts[1])] && shellExecFlags[strings.TrimSpace(parts[2])] {
		return strings.TrimSpace(parts[3])
	}
	formatted := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			formatted = append(formatted, "''")
		} else if strings.ContainsAny(p, " \t\n'\"") {
			formatted = append(formatted, strconv.Quote(p))
		} else {
			formatted = append(formatted, p)
		}
	}
	return strings.TrimSpace(strings.Join(formatted, " "))
}

func extractToolExitCode(outMap map[string]any) (int, bool) {
	if ec, ok := getMapIntAny(outMap, "exit_code", "exitCode", "code"); ok {
		return ec, true
	}
	for _, nestKey := range []string{"metadata", "result"} {
		if nest, ok := outMap[nestKey].(map[string]any); ok {
			if ec, ok := getMapIntAny(nest, "exit_code", "exitCode", "code"); ok {
				return ec, true
			}
		}
	}
	return 0, false
}

func extractToolDiff(content []acp.ToolCallContent, inMap map[string]any, kind string) (string, toolDiffStats, bool) {
	var pairs []rawEditPair
	for _, c := range content {
		if c.Diff != nil {
			pairs = append(pairs, rawEditPair{strings.TrimSpace(c.Diff.Path), c.Diff.OldText, c.Diff.NewText})
		}
	}
	if len(pairs) == 0 && inMap != nil {
		pairs = extractRawInputEdits(inMap)
	}
	if len(pairs) > 0 {
		var blocks []string
		var total toolDiffStats
		multiPaths := len(pairs) > 1 && pairs[0].path != ""
		for _, pair := range pairs {
			text, st := computeUnifiedDiff(pair.oldText, pair.newText)
			total.Added, total.Removed = total.Added+st.Added, total.Removed+st.Removed
			if text != "" {
				if multiPaths && pair.path != "" {
					text = fmt.Sprintf("--- a/%s\n+++ b/%s\n%s", pair.path, pair.path, text)
				}
				blocks = append(blocks, text)
			}
		}
		if len(blocks) > 0 || total.Added > 0 || total.Removed > 0 {
			return boundDiffText(strings.Join(blocks, "\n")), total, true
		}
	}
	if patch := getMapStringAny(inMap, "patch", "diff"); patch != "" {
		return boundDiffText(patch), countPatchDiffStats(patch), true
	}
	if kind == "edit" {
		if body, ok := getMapRawStringAny(inMap, "Content", "content", "CodeContent", "code_content"); ok && body != "" {
			text, st := computeUnifiedDiff(nil, body)
			return boundDiffText(text), st, true
		}
	}
	return "", toolDiffStats{}, false
}

type rawEditPair struct {
	path    string
	oldText *string
	newText string
}

func readRawEditPair(m map[string]any) (rawEditPair, bool) {
	oldText, hasOld := getMapRawStringAny(m, "Target", "old_string", "old_str", "OldString", "oldText", "TargetContent")
	newText, hasNew := getMapRawStringAny(m, "Replacement", "new_string", "new_str", "NewString", "newText", "ReplacementContent")
	if !hasOld && !hasNew {
		return rawEditPair{}, false
	}
	return rawEditPair{oldText: &oldText, newText: newText}, true
}

func extractRawInputEdits(inMap map[string]any) []rawEditPair {
	var pairs []rawEditPair
	for _, arrKey := range []string{"Edits", "edits", "ReplacementChunks"} {
		rawArr, _ := inMap[arrKey].([]any)
		for _, elem := range rawArr {
			if m, ok := elem.(map[string]any); ok {
				if pair, ok := readRawEditPair(m); ok {
					pairs = append(pairs, pair)
				}
			}
		}
	}
	if len(pairs) > 0 {
		return pairs
	}
	if pair, ok := readRawEditPair(inMap); ok {
		return []rawEditPair{pair}
	}
	return nil
}

func countPatchDiffStats(patch string) toolDiffStats {
	var st toolDiffStats
	for _, line := range strings.Split(strings.ReplaceAll(patch, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "*** ") || strings.HasPrefix(line, "@@") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			st.Added++
		} else if strings.HasPrefix(line, "-") {
			st.Removed++
		}
	}
	return st
}

func splitDiffLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		return lines[:len(lines)-1]
	}
	return lines
}

type diffOpKind uint8

const (
	diffOpEqual diffOpKind = iota
	diffOpDelete
	diffOpInsert
)

type diffOp struct {
	kind diffOpKind
	line string
}

func formatWholeFileDiff(lines []string, prefix byte, header string) string {
	var sb strings.Builder
	sb.WriteString(header + "\n")
	limit := min(len(lines), maxToolDiffLines+5)
	for _, ln := range lines[:limit] {
		sb.WriteByte(prefix)
		sb.WriteString(ln + "\n")
	}
	if limit < len(lines) {
		sb.WriteString("... (diff truncated)")
	}
	return strings.TrimRight(sb.String(), "\n")
}

func computeUnifiedDiff(oldText *string, newText string) (string, toolDiffStats) {
	var oldLines []string
	if oldText != nil {
		oldLines = splitDiffLines(*oldText)
	}
	newLines := splitDiffLines(newText)
	switch {
	case len(oldLines) == 0 && len(newLines) == 0:
		return "", toolDiffStats{}
	case len(oldLines) == 0:
		return formatWholeFileDiff(newLines, '+', fmt.Sprintf("@@ -0,0 +1,%d @@", len(newLines))), toolDiffStats{Added: len(newLines)}
	case len(newLines) == 0:
		return formatWholeFileDiff(oldLines, '-', fmt.Sprintf("@@ -1,%d +0,0 @@", len(oldLines))), toolDiffStats{Removed: len(oldLines)}
	}

	prefix, suffix := 0, 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	if prefix == len(oldLines) && prefix == len(newLines) {
		return "", toolDiffStats{}
	}
	for suffix < len(oldLines)-prefix && suffix < len(newLines)-prefix && oldLines[len(oldLines)-1-suffix] == newLines[len(newLines)-1-suffix] {
		suffix++
	}
	midOld, midNew := oldLines[prefix:len(oldLines)-suffix], newLines[prefix:len(newLines)-suffix]

	ctxBefore := max(0, prefix-unifiedDiffContextLine)
	var ops []diffOp
	for _, ln := range oldLines[ctxBefore:prefix] {
		ops = append(ops, diffOp{diffOpEqual, ln})
	}
	var stats toolDiffStats
	if len(midOld)*len(midNew) <= maxDiffLCSMatrixCells {
		midOps, added, removed := lcsDiffOps(midOld, midNew)
		ops, stats = append(ops, midOps...), toolDiffStats{added, removed}
	} else {
		for _, ln := range midOld {
			ops = append(ops, diffOp{diffOpDelete, ln})
		}
		for _, ln := range midNew {
			ops = append(ops, diffOp{diffOpInsert, ln})
		}
		stats = toolDiffStats{len(midNew), len(midOld)}
	}
	for _, ln := range oldLines[len(oldLines)-suffix : len(oldLines)-suffix+min(suffix, unifiedDiffContextLine)] {
		ops = append(ops, diffOp{diffOpEqual, ln})
	}
	return formatDiffHunks(ops, ctxBefore+1, ctxBefore+1), stats
}

func lcsDiffOps(a, b []string) ([]diffOp, int, int) {
	m, n, cols := len(a), len(b), len(b)+1
	dp := make([]int32, (m+1)*cols)
	for i := m - 1; i >= 0; i-- {
		row, nextRow := i*cols, (i+1)*cols
		for j := n - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[row+j] = dp[nextRow+j+1] + 1
			} else {
				dp[row+j] = max(dp[nextRow+j], dp[row+j+1])
			}
		}
	}
	ops := make([]diffOp, 0, m+n)
	i, j, added, removed := 0, 0, 0, 0
	for i < m && j < n {
		if a[i] == b[j] {
			ops, i, j = append(ops, diffOp{diffOpEqual, a[i]}), i+1, j+1
		} else if dp[(i+1)*cols+j] >= dp[i*cols+j+1] {
			ops, removed, i = append(ops, diffOp{diffOpDelete, a[i]}), removed+1, i+1
		} else {
			ops, added, j = append(ops, diffOp{diffOpInsert, b[j]}), added+1, j+1
		}
	}
	for ; i < m; i++ {
		ops, removed = append(ops, diffOp{diffOpDelete, a[i]}), removed+1
	}
	for ; j < n; j++ {
		ops, added = append(ops, diffOp{diffOpInsert, b[j]}), added+1
	}
	return ops, added, removed
}

func formatDiffHunks(ops []diffOp, baseOldLine, baseNewLine int) string {
	oldLines, newLines := make([]int, len(ops)), make([]int, len(ops))
	ol, nl := baseOldLine, baseNewLine
	type span struct{ start, end int }
	var hunks []span
	for i, op := range ops {
		oldLines[i], newLines[i] = ol, nl
		if op.kind != diffOpInsert {
			ol++
		}
		if op.kind != diffOpDelete {
			nl++
		}
		if op.kind != diffOpEqual {
			s, e := max(0, i-unifiedDiffContextLine), min(len(ops), i+unifiedDiffContextLine+1)
			if len(hunks) > 0 && s <= hunks[len(hunks)-1].end {
				hunks[len(hunks)-1].end = max(hunks[len(hunks)-1].end, e)
			} else {
				hunks = append(hunks, span{s, e})
			}
		}
	}
	var sb strings.Builder
	emitted, prefixes := 0, [3]byte{' ', '-', '+'}
	for _, h := range hunks {
		if emitted >= maxToolDiffLines+5 {
			break
		}
		oldCount, newCount := 0, 0
		for _, op := range ops[h.start:h.end] {
			if op.kind != diffOpInsert {
				oldCount++
			}
			if op.kind != diffOpDelete {
				newCount++
			}
		}
		fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", oldLines[h.start], oldCount, newLines[h.start], newCount)
		emitted++
		for _, op := range ops[h.start:h.end] {
			if emitted >= maxToolDiffLines+5 {
				break
			}
			sb.WriteByte(prefixes[op.kind])
			sb.WriteString(op.line + "\n")
			emitted++
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

func boundDiffText(raw string) string {
	s := strings.TrimRight(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	if s == "" {
		return ""
	}
	const truncMarker = "\n... (diff truncated)"
	lines := strings.Split(s, "\n")
	truncated := len(lines) > maxToolDiffLines
	if truncated {
		s = strings.Join(lines[:maxToolDiffLines-1], "\n")
	}
	if !truncated && len(s) <= maxToolDiffBytes {
		return s
	}
	if truncated && len(s)+len(truncMarker) <= maxToolDiffBytes {
		return s + truncMarker
	}
	budget := maxToolDiffBytes - len(truncMarker)
	cut := truncateUTF8Raw(s, budget)
	if idx := strings.LastIndexByte(cut, '\n'); idx > budget/2 {
		cut = cut[:idx]
	}
	return cut + truncMarker
}

func collectToolOutputText(content []acp.ToolCallContent, rawOutput json.RawMessage, outMap map[string]any, outMapValid bool) string {
	var textParts []string
	for _, c := range content {
		if c.Content != nil && c.Content.Content.Text != nil {
			if t := strings.TrimSpace(c.Content.Content.Text.Text); t != "" {
				textParts = append(textParts, t)
			}
		}
	}
	if len(textParts) > 0 {
		return strings.Join(textParts, "\n")
	}
	trimmed := bytes.TrimSpace(rawOutput)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return strings.TrimSpace(s)
		}
	}
	if outMapValid && len(outMap) > 0 {
		stdout, stderr := getMapStringAny(outMap, "stdout", "Stdout"), getMapStringAny(outMap, "stderr", "Stderr")
		if stdout != "" || stderr != "" {
			return strings.Trim(stdout+"\n"+stderr, "\n")
		}
		if s := getMapStringAny(outMap, "output", "aggregated_output", "formatted_output", "text", "result", "error", "message"); s != "" {
			return s
		}
		filtered := make(map[string]any, len(outMap))
		for k, v := range outMap {
			if lk := strings.ToLower(k); lk != "exit_code" && lk != "exitcode" {
				filtered[k] = v
			}
		}
		if len(filtered) > 0 {
			if b, err := json.Marshal(filtered); err == nil {
				return string(b)
			}
		}
		return ""
	}
	var compact bytes.Buffer
	if json.Valid(trimmed) && json.Compact(&compact, trimmed) == nil {
		if s := strings.TrimSpace(compact.String()); s != "{}" && s != "[]" {
			return s
		}
	}
	return ""
}

var bulkyArgKeys = map[string]bool{
	"content": true, "codecontent": true, "code_content": true,
	"target": true, "replacement": true, "edits": true, "replacementchunks": true,
	"targetcontent": true, "replacementcontent": true,
	"old_string": true, "new_string": true, "old_str": true, "new_str": true,
	"oldstring": true, "newstring": true, "oldtext": true, "newtext": true,
	"commandline": true, "command_line": true, "command": true, "cmd": true,
	"patch": true, "diff": true,
}

var locationArgKeys = map[string]bool{
	"path": true, "file_path": true, "filepath": true, "target_file": true, "targetfile": true,
	"absolutepath": true, "absolute_path": true, "filename": true, "file": true,
	"startline": true, "start_line": true, "endline": true, "end_line": true,
	"line": true, "offset": true, "limit": true,
}

func extractToolArgs(inMap map[string]any, kind string, hasLocations bool) string {
	if len(inMap) == 0 {
		return ""
	}
	stripLoc := hasLocations && (kind == "read" || kind == "edit")
	filtered := make(map[string]any, len(inMap))
	for k, v := range inMap {
		lk := strings.ToLower(strings.TrimSpace(k))
		if bulkyArgKeys[lk] || (stripLoc && locationArgKeys[lk]) {
			continue
		}
		if val := sanitizeArgValue(v, 0); val != nil {
			filtered[k] = val
		}
	}
	if len(filtered) == 0 {
		return ""
	}
	b, err := json.MarshalIndent(filtered, "", "  ")
	if err != nil {
		return ""
	}
	return truncateUTF8(string(b), maxToolArgsBytes, "…")
}

func sanitizeArgValue(v any, depth int) any {
	if v == nil || depth > 4 {
		return nil
	}
	switch x := v.(type) {
	case string:
		return truncateUTF8(x, maxToolArgValueBytes, "…")
	case []any:
		out := make([]any, 0, min(len(x), 16))
		for _, item := range x[:min(len(x), 16)] {
			if clean := sanitizeArgValue(item, depth+1); clean != nil {
				out = append(out, clean)
			}
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if clean := sanitizeArgValue(val, depth+1); clean != nil {
				out[k] = clean
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	default:
		return v
	}
}

func getMapRawStringAny(m map[string]any, keys ...string) (string, bool) {
	for _, k := range keys {
		if s, ok := m[k].(string); ok {
			return s, true
		}
	}
	return "", false
}

func getMapIntAny(m map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			if v == float64(int(v)) {
				return int(v), true
			}
		case int:
			return v, true
		case int64:
			return int(v), true
		}
	}
	return 0, false
}

func advanceToRuneStart(s string, idx int) int {
	for idx < len(s) && !utf8.RuneStart(s[idx]) {
		idx++
	}
	return idx
}

func truncateUTF8Raw(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

func truncateUTF8(s string, maxBytes int, suffix string) string {
	if len(s) <= maxBytes {
		return s
	}
	if budget := maxBytes - len(suffix); budget > 0 {
		return truncateUTF8Raw(s, budget) + suffix
	}
	return truncateUTF8Raw(suffix, maxBytes)
}

func truncateHeadTailUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	var b boundedHeadTailBuf
	b.Append(s)
	return b.String()
}
