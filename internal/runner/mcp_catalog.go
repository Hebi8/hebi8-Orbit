package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	acp "github.com/coder/acp-go-sdk"
)

// mcpPrecheckError marks a local MCP catalog precheck failure that occurred before
// any live warm provider session or delegate token was mutated.
type mcpPrecheckError struct {
	err error
}

func (e *mcpPrecheckError) Error() string { return e.err.Error() }
func (e *mcpPrecheckError) Unwrap() error { return e.err }

type mcpJSONFile struct {
	MCPServers map[string]mcpJSONEntry `json:"mcpServers"`
}

type mcpJSONEntry struct {
	Type     string            `json:"type,omitempty"`
	Command  string            `json:"command,omitempty"`
	Args     []string          `json:"args,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	URL      string            `json:"url,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	Disabled bool              `json:"disabled,omitempty"`
	Enabled  *bool             `json:"enabled,omitempty"`
}

type mcpCatalog struct {
	mu               sync.Mutex
	cachedPath       string
	cachedMergedPATH string
	hasStat          bool
	mtimeNano        int64
	size             int64
	servers          map[string]acp.McpServer
	names            []string
}

func (r *Runner) mcpCatalogPath() string {
	if dir := strings.TrimSpace(r.cfg.ConfigDir); dir != "" {
		return filepath.Join(protocol.ExpandPath(dir), "mcp.json")
	}
	if dir := strings.TrimSpace(r.cfg.DataDir); dir != "" {
		return filepath.Join(protocol.ExpandPath(dir), "mcp.json")
	}
	return ""
}

func (r *Runner) effectiveMergedPATH() string {
	if r.agentMgr != nil {
		if mp := strings.TrimSpace(r.agentMgr.MergedPATH()); mp != "" {
			return mp
		}
	}
	return os.Getenv("PATH")
}

// AvailableMCPNames returns the sorted list of enabled external MCP server names from
// <configDir>/mcp.json (stat-cached by mtime + size). Names only — never secrets or args.
func (r *Runner) AvailableMCPNames() []string {
	path := r.mcpCatalogPath()
	if path == "" {
		return nil
	}
	_, names, err := r.mcpCatalog.load(path, r.effectiveMergedPATH())
	if err != nil {
		slog.Warn("runner: failed to load local MCP catalog", "path", path, "err", err)
		return nil
	}
	return names
}

// resolveRequestedMCPs resolves canonical external MCP server names against the local
// <configDir>/mcp.json catalog and returns the ordered ACP server list plus a deterministic
// definition hash for warm session invalidation.
func (r *Runner) resolveRequestedMCPs(names []string) ([]acp.McpServer, string, error) {
	norm := protocol.NormalizeMCPNames(names)
	if len(norm) == 0 {
		return nil, "", nil
	}
	path := r.mcpCatalogPath()
	if path == "" {
		return nil, "", &mcpPrecheckError{err: fmt.Errorf("requested MCP server(s) %s cannot be resolved on machine %s: no configDir configured for mcp.json", strings.Join(norm, ", "), r.cfg.MachineID)}
	}
	servers, _, err := r.mcpCatalog.load(path, r.effectiveMergedPATH())
	if err != nil {
		return nil, "", &mcpPrecheckError{err: fmt.Errorf("load MCP catalog %s on machine %s: %w", path, r.cfg.MachineID, err)}
	}
	resolved := make([]acp.McpServer, 0, len(norm))
	var missing []string
	for _, name := range norm {
		srv, ok := servers[name]
		if !ok {
			missing = append(missing, name)
			continue
		}
		resolved = append(resolved, cloneACPMCPServer(srv))
	}
	if len(missing) > 0 {
		return nil, "", &mcpPrecheckError{err: fmt.Errorf("requested MCP server(s) %s not configured in %s on machine %s", strings.Join(missing, ", "), path, r.cfg.MachineID)}
	}
	return resolved, hashACPMCPServers(resolved), nil
}

func (c *mcpCatalog) load(path, mergedPATH string) (map[string]acp.McpServer, []string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			c.cachedPath = path
			c.cachedMergedPATH = mergedPATH
			c.hasStat = false
			c.mtimeNano = 0
			c.size = 0
			c.servers = nil
			c.names = nil
			return nil, nil, nil
		}
		return nil, nil, err
	}
	if fi.IsDir() {
		return nil, nil, fmt.Errorf("%s is a directory", path)
	}
	mtime := fi.ModTime().UnixNano()
	size := fi.Size()
	if c.hasStat && c.cachedPath == path && c.cachedMergedPATH == mergedPATH && c.mtimeNano == mtime && c.size == size {
		return c.servers, append([]string(nil), c.names...), nil
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			c.cachedPath = path
			c.cachedMergedPATH = mergedPATH
			c.hasStat = false
			c.mtimeNano = 0
			c.size = 0
			c.servers = nil
			c.names = nil
			return nil, nil, nil
		}
		return nil, nil, err
	}

	var parsed mcpJSONFile
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &parsed); err != nil {
			var synErr *json.SyntaxError
			if errors.As(err, &synErr) {
				return nil, nil, fmt.Errorf("invalid JSON syntax at byte %d", synErr.Offset)
			}
			var typeErr *json.UnmarshalTypeError
			if errors.As(err, &typeErr) && typeErr.Field != "" {
				return nil, nil, fmt.Errorf("invalid JSON field %q", typeErr.Field)
			}
			return nil, nil, errors.New("invalid JSON format")
		}
	}

	servers := make(map[string]acp.McpServer, len(parsed.MCPServers))
	names := make([]string, 0, len(parsed.MCPServers))
	for name, entry := range parsed.MCPServers {
		if !protocol.IsValidMCPName(name) {
			continue
		}
		if entry.Disabled || (entry.Enabled != nil && !*entry.Enabled) {
			continue
		}
		srv, ok := buildExternalACPMCPServer(name, entry, mergedPATH)
		if !ok {
			continue
		}
		servers[name] = srv
		names = append(names, name)
	}
	sort.Strings(names)

	c.cachedPath = path
	c.cachedMergedPATH = mergedPATH
	c.hasStat = true
	c.mtimeNano = mtime
	c.size = size
	c.servers = servers
	c.names = names
	return c.servers, append([]string(nil), c.names...), nil
}

func buildExternalACPMCPServer(name string, entry mcpJSONEntry, mergedPATH string) (acp.McpServer, bool) {
	typ := strings.ToLower(strings.TrimSpace(entry.Type))
	cmd := strings.TrimSpace(entry.Command)
	u := strings.TrimSpace(entry.URL)

	switch {
	case typ == "sse":
		if u == "" {
			return acp.McpServer{}, false
		}
		return acp.McpServer{
			Sse: &acp.McpServerSseInline{
				Type:    "sse",
				Name:    name,
				Url:     u,
				Headers: buildACPHeaders(entry.Headers),
			},
		}, true

	case typ == "http" || typ == "streamable-http" || typ == "streamable_http" || (typ == "" && cmd == "" && u != ""):
		if u == "" {
			return acp.McpServer{}, false
		}
		return acp.McpServer{
			Http: &acp.McpServerHttpInline{
				Type:    "http",
				Name:    name,
				Url:     u,
				Headers: buildACPHeaders(entry.Headers),
			},
		}, true

	case typ == "" || typ == "stdio":
		if cmd == "" {
			return acp.McpServer{}, false
		}
		resolvedCmd := resolveMCPCommand(cmd, mergedPATH)
		args := make([]string, len(entry.Args))
		copy(args, entry.Args)
		return acp.McpServer{
			Stdio: &acp.McpServerStdio{
				Name:    name,
				Command: resolvedCmd,
				Args:    args,
				Env:     buildACPEnvVariables(entry.Env),
			},
		}, true

	default:
		return acp.McpServer{}, false
	}
}

func buildACPEnvVariables(env map[string]string) []acp.EnvVariable {
	if len(env) == 0 {
		return []acp.EnvVariable{}
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]acp.EnvVariable, 0, len(keys))
	for _, k := range keys {
		out = append(out, acp.EnvVariable{Name: k, Value: env[k]})
	}
	return out
}

func buildACPHeaders(headers map[string]string) []acp.HttpHeader {
	if len(headers) == 0 {
		return []acp.HttpHeader{}
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]acp.HttpHeader, 0, len(keys))
	for _, k := range keys {
		out = append(out, acp.HttpHeader{Name: k, Value: headers[k]})
	}
	return out
}

func resolveMCPCommand(cmd, mergedPATH string) string {
	cmd = protocol.ExpandPath(strings.TrimSpace(cmd))
	if cmd == "" {
		return ""
	}
	// If the user provided a path (contains a separator), keep it as-is (absolutizing relative paths only if needed).
	if strings.ContainsAny(cmd, `/\`) {
		return cmd
	}
	if found := findExecutableInPATH(cmd, mergedPATH); found != "" {
		if abs, err := filepath.Abs(found); err == nil {
			return abs
		}
		return found
	}
	if p, err := exec.LookPath(cmd); err == nil && p != "" {
		if abs, aErr := filepath.Abs(p); aErr == nil {
			return abs
		}
		return p
	}
	return cmd
}

func classifyExternalMCPSessionError(err error) string {
	if err == nil {
		return "session_open_failed"
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.ErrClosedPipe):
		return "connection_closed"
	case isMCPUnsupportedError(err):
		return "mcp_unsupported"
	}
	var reqErr *acp.RequestError
	if errors.As(err, &reqErr) && reqErr != nil {
		return fmt.Sprintf("acp_rpc_error_%d", reqErr.Code)
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "deadline exceeded") || strings.Contains(msg, "timeout") || strings.Contains(msg, "timed out"):
		return "timeout"
	case strings.Contains(msg, "context canceled") || strings.Contains(msg, "canceled"):
		return "canceled"
	case strings.Contains(msg, "connection closed") || strings.Contains(msg, "broken pipe") || strings.Contains(msg, "connection reset") || strings.Contains(msg, "closed pipe") || strings.Contains(msg, "eof"):
		return "connection_closed"
	case strings.Contains(msg, "permission denied") || strings.Contains(msg, "eacces"):
		return "permission_denied"
	case strings.Contains(msg, "no such file") || strings.Contains(msg, "enoent") || strings.Contains(msg, "executable"):
		return "executable_not_found"
	case strings.Contains(msg, "connection refused") || strings.Contains(msg, "econnrefused"):
		return "connection_refused"
	case strings.Contains(msg, "exit status") || strings.Contains(msg, "exited") || strings.Contains(msg, "spawn"):
		return "process_exited"
	case strings.Contains(msg, "initialize") || strings.Contains(msg, "handshake"):
		return "mcp_initialize_failed"
	default:
		return "session_open_failed"
	}
}

// sanitizeExternalMCPSessionError redacts upstream ACP session-open errors whenever external MCP
// definitions were passed over the wire so commands, args, env vars, URLs, and auth headers
// echoed in ACP RequestError.Message / Data never cross the Runner->Hub boundary.
func sanitizeExternalMCPSessionError(op string, adapter protocol.Adapter, machineID string, mcpNames []string, err error) error {
	category := classifyExternalMCPSessionError(err)
	return fmt.Errorf("%s (%s) with external MCP [%s] on machine %s failed (%s)",
		op, adapter, strings.Join(mcpNames, ", "), machineID, category)
}

func cloneACPMCPServer(srv acp.McpServer) acp.McpServer {
	var out acp.McpServer
	if srv.Stdio != nil {
		cp := *srv.Stdio
		cp.Args = append([]string{}, srv.Stdio.Args...)
		cp.Env = append([]acp.EnvVariable{}, srv.Stdio.Env...)
		out.Stdio = &cp
	}
	if srv.Http != nil {
		cp := *srv.Http
		cp.Headers = append([]acp.HttpHeader{}, srv.Http.Headers...)
		out.Http = &cp
	}
	if srv.Sse != nil {
		cp := *srv.Sse
		cp.Headers = append([]acp.HttpHeader{}, srv.Sse.Headers...)
		out.Sse = &cp
	}
	return out
}

func hashACPMCPServers(servers []acp.McpServer) string {
	if len(servers) == 0 {
		return ""
	}
	raw, err := json.Marshal(servers)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
