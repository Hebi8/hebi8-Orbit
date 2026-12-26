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
	"net/url"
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

// mcpCatalogError marks a structured local MCP catalog validation or I/O error
// with a stable API error code and a secret-free message.
type mcpCatalogError struct {
	code string
	msg  string
}

func (e *mcpCatalogError) Error() string { return e.msg }

// mcpCatalogRPCError maps catalog errors to wire-safe RPC error codes and messages,
// ensuring raw OS filesystem paths or home directories never cross the Runner->Hub boundary.
func mcpCatalogRPCError(err error) (code, msg string) {
	var ce *mcpCatalogError
	if errors.As(err, &ce) && ce != nil && ce.code != "" {
		return ce.code, ce.msg
	}
	slog.Warn("runner: local MCP catalog RPC failed", "err", err)
	return "ERR_MCP_CATALOG", "failed to access local mcp.json"
}

func replyMCPCatalogRPC(res *protocol.RunnerRPCResultFrame, out protocol.MachineMCPCatalogResponse, err error) {
	if err != nil {
		code, msg := mcpCatalogRPCError(err)
		res.Error = msg
		res.Data = map[string]any{"errorCode": code}
		return
	}
	res.OK = true
	raw, _ := json.Marshal(out)
	_ = json.Unmarshal(raw, &res.Data)
}

func sanitizeMCPConfigPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	cleanPath := filepath.Clean(path)
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		cleanHome := filepath.Clean(home)
		if cleanPath == cleanHome {
			return "~"
		}
		if rel, rErr := filepath.Rel(cleanHome, cleanPath); rErr == nil && rel != "" && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "~/" + filepath.ToSlash(rel)
		}
		// Fallback when symlink resolution differs (e.g. /var -> /private/var on macOS).
		if evalHome, hErr := filepath.EvalSymlinks(cleanHome); hErr == nil && evalHome != "" {
			evalDir, dErr := filepath.EvalSymlinks(filepath.Dir(cleanPath))
			if dErr == nil && evalDir != "" {
				evalPath := filepath.Join(evalDir, filepath.Base(cleanPath))
				if evalPath == evalHome {
					return "~"
				}
				if rel, rErr := filepath.Rel(evalHome, evalPath); rErr == nil && rel != "" && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					return "~/" + filepath.ToSlash(rel)
				}
			}
		}
	}
	return filepath.ToSlash(cleanPath)
}

func sanitizeMCPJSONError(err error) string {
	var synErr *json.SyntaxError
	if errors.As(err, &synErr) {
		return fmt.Sprintf("invalid JSON syntax at byte %d", synErr.Offset)
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) && typeErr.Field != "" {
		return fmt.Sprintf("invalid JSON field %q", typeErr.Field)
	}
	return "invalid JSON format"
}

func sortedMapKeys(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func validateMCPHTTPURL(raw string) (string, error) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return "", &mcpCatalogError{code: "ERR_INVALID_MCP_CONFIG", msg: "url is required for http/sse MCP server"}
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return "", &mcpCatalogError{code: "ERR_INVALID_MCP_CONFIG", msg: "invalid MCP server URL"}
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || strings.TrimSpace(parsed.Hostname()) == "" {
		return "", &mcpCatalogError{code: "ERR_INVALID_MCP_CONFIG", msg: "MCP server URL must use http:// or https:// with a non-empty hostname"}
	}
	return u, nil
}

func mergeMCPSecretMap(existing map[string]string, deleteKeys []string, setMap map[string]string, label string) (map[string]string, error) {
	out := make(map[string]string, len(existing)+len(setMap))
	for k, v := range existing {
		out[k] = v
	}
	for _, rawKey := range deleteKeys {
		delete(out, rawKey)
		if trimmed := strings.TrimSpace(rawKey); trimmed != "" {
			delete(out, trimmed)
		}
	}
	for rawKey, v := range setMap {
		key := strings.TrimSpace(rawKey)
		if key == "" {
			return nil, &mcpCatalogError{code: "ERR_INVALID_MCP_CONFIG", msg: fmt.Sprintf("%s key must not be empty", label)}
		}
		if key != rawKey {
			delete(out, rawKey)
		}
		out[key] = v
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func normalizeImportedSecretMap(raw map[string]string, label string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for rawKey, v := range raw {
		key := strings.TrimSpace(rawKey)
		if key == "" {
			return nil, &mcpCatalogError{code: "ERR_INVALID_MCP_CONFIG", msg: fmt.Sprintf("%s key must not be empty", label)}
		}
		out[key] = v
	}
	return out, nil
}

func classifyMCPTransport(entry mcpJSONEntry) (protocol.MachineMCPTransport, bool) {
	typ := strings.ToLower(strings.TrimSpace(entry.Type))
	cmd := strings.TrimSpace(entry.Command)
	u := strings.TrimSpace(entry.URL)
	switch {
	case typ == "sse":
		return protocol.MachineMCPTransportSSE, true
	case typ == "http" || typ == "streamable-http" || typ == "streamable_http" || (typ == "" && cmd == "" && u != ""):
		return protocol.MachineMCPTransportHTTP, true
	case typ == "" || typ == "stdio":
		return protocol.MachineMCPTransportStdio, true
	default:
		return "", false
	}
}

func isMCPEntryEnabled(entry mcpJSONEntry) bool {
	return !entry.Disabled && (entry.Enabled == nil || *entry.Enabled)
}

func entryToServerView(name string, entry mcpJSONEntry) (protocol.MachineMCPServerView, bool) {
	if !protocol.IsValidMCPName(name) {
		return protocol.MachineMCPServerView{}, false
	}
	transport, ok := classifyMCPTransport(entry)
	if !ok {
		return protocol.MachineMCPServerView{}, false
	}
	enabled := isMCPEntryEnabled(entry)
	switch transport {
	case protocol.MachineMCPTransportStdio:
		cmd := strings.TrimSpace(entry.Command)
		if cmd == "" {
			return protocol.MachineMCPServerView{}, false
		}
		var args []string
		if len(entry.Args) > 0 {
			args = append([]string(nil), entry.Args...)
		}
		return protocol.MachineMCPServerView{
			Name:    name,
			Type:    protocol.MachineMCPTransportStdio,
			Enabled: enabled,
			Command: cmd,
			Args:    args,
			EnvKeys: sortedMapKeys(entry.Env),
		}, true
	case protocol.MachineMCPTransportHTTP, protocol.MachineMCPTransportSSE:
		u, err := validateMCPHTTPURL(entry.URL)
		if err != nil {
			return protocol.MachineMCPServerView{}, false
		}
		return protocol.MachineMCPServerView{
			Name:       name,
			Type:       transport,
			Enabled:    enabled,
			URL:        u,
			HeaderKeys: sortedMapKeys(entry.Headers),
		}, true
	default:
		return protocol.MachineMCPServerView{}, false
	}
}

func buildCatalogViewsAndACP(rawServers map[string]json.RawMessage, mergedPATH string) (map[string]acp.McpServer, []string, []protocol.MachineMCPServerView) {
	acpServers := make(map[string]acp.McpServer, len(rawServers))
	availNames := make([]string, 0, len(rawServers))
	views := make([]protocol.MachineMCPServerView, 0, len(rawServers))

	for name, rawEntry := range rawServers {
		if !protocol.IsValidMCPName(name) {
			continue
		}
		var entry mcpJSONEntry
		if err := json.Unmarshal(rawEntry, &entry); err != nil {
			continue
		}
		view, ok := entryToServerView(name, entry)
		if !ok {
			continue
		}
		views = append(views, view)
		if view.Enabled {
			if srv, ok := buildExternalACPMCPServer(name, entry, mergedPATH); ok {
				acpServers[name] = srv
				availNames = append(availNames, name)
			}
		}
	}
	sort.Strings(availNames)
	sort.Slice(views, func(i, j int) bool { return views[i].Name < views[j].Name })
	return acpServers, availNames, views
}

func readRawMCPDocLocked(path string) (map[string]json.RawMessage, map[string]json.RawMessage, os.FileInfo, bool, error) {
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]json.RawMessage{}, map[string]json.RawMessage{}, nil, false, nil
		}
		return nil, nil, nil, false, err
	}
	if fi.IsDir() {
		return nil, nil, nil, false, &mcpCatalogError{code: "ERR_INVALID_MCP_CONFIG", msg: "mcp.json path is a directory"}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]json.RawMessage{}, map[string]json.RawMessage{}, nil, false, nil
		}
		return nil, nil, nil, false, err
	}
	top := map[string]json.RawMessage{}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &top); err != nil {
			return nil, nil, nil, false, &mcpCatalogError{code: "ERR_INVALID_MCP_CONFIG", msg: sanitizeMCPJSONError(err)}
		}
	}
	servers := map[string]json.RawMessage{}
	if rawServers, ok := top["mcpServers"]; ok && len(strings.TrimSpace(string(rawServers))) > 0 && strings.TrimSpace(string(rawServers)) != "null" {
		if err := json.Unmarshal(rawServers, &servers); err != nil {
			return nil, nil, nil, false, &mcpCatalogError{code: "ERR_INVALID_MCP_CONFIG", msg: sanitizeMCPJSONError(err)}
		}
	}
	return top, servers, fi, true, nil
}

func writeRawMCPDocAtomicLocked(path string, top, servers map[string]json.RawMessage) (os.FileInfo, error) {
	if top == nil {
		top = map[string]json.RawMessage{}
	}
	if servers == nil {
		servers = map[string]json.RawMessage{}
	}
	rawServers, err := json.Marshal(servers)
	if err != nil {
		return nil, err
	}
	top["mcpServers"] = rawServers
	out, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return nil, err
	}
	out = append(out, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, ".mcp.json.tmp-*")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if _, err := tmp.Write(out); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return nil, err
	}
	cleanupTmp = false
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	return fi, nil
}

func (c *mcpCatalog) updateCacheLocked(path, mergedPATH string, fi os.FileInfo, servers map[string]acp.McpServer, names []string) {
	c.cachedPath = path
	c.cachedMergedPATH = mergedPATH
	if fi != nil {
		c.hasStat = true
		c.mtimeNano = fi.ModTime().UnixNano()
		c.size = fi.Size()
		c.servers = servers
		c.names = append([]string(nil), names...)
	} else {
		c.hasStat = false
		c.mtimeNano = 0
		c.size = 0
		c.servers = nil
		c.names = nil
	}
}

// GetMCPCatalog reads the Runner's local <configDir>/mcp.json and returns sanitized server views
// (both enabled and disabled valid entries) plus sorted enabled names, with zero secret values.
func (r *Runner) GetMCPCatalog() (protocol.MachineMCPCatalogResponse, error) {
	path := r.mcpCatalogPath()
	if path == "" {
		return protocol.MachineMCPCatalogResponse{}, &mcpCatalogError{code: "ERR_MCP_CATALOG_UNAVAILABLE", msg: "no configDir configured for mcp.json"}
	}
	mergedPATH := r.effectiveMergedPATH()

	r.mcpCatalog.mu.Lock()
	defer r.mcpCatalog.mu.Unlock()

	_, rawServers, fi, exists, err := readRawMCPDocLocked(path)
	if err != nil {
		return protocol.MachineMCPCatalogResponse{}, err
	}
	acpServers, availNames, views := buildCatalogViewsAndACP(rawServers, mergedPATH)
	if exists {
		r.mcpCatalog.updateCacheLocked(path, mergedPATH, fi, acpServers, availNames)
	} else {
		r.mcpCatalog.updateCacheLocked(path, mergedPATH, nil, nil, nil)
	}
	return protocol.MachineMCPCatalogResponse{
		MachineID:     r.cfg.MachineID,
		ConfigPath:    sanitizeMCPConfigPath(path),
		Servers:       views,
		AvailableMCPs: availNames,
	}, nil
}

// UpsertMCPServer creates or updates a single server entry in <configDir>/mcp.json atomically,
// preserving untouched sibling entries and unchanged secrets on disk.
func (r *Runner) UpsertMCPServer(name string, req protocol.UpsertMachineMCPRequest) (protocol.MachineMCPCatalogResponse, error) {
	if !protocol.IsValidMCPName(name) {
		return protocol.MachineMCPCatalogResponse{}, &mcpCatalogError{
			code: "ERR_INVALID_MCP_NAME",
			msg:  "invalid or reserved MCP server name",
		}
	}
	transport := protocol.MachineMCPTransport(strings.ToLower(strings.TrimSpace(string(req.Type))))
	if !transport.IsValid() {
		return protocol.MachineMCPCatalogResponse{}, &mcpCatalogError{
			code: "ERR_INVALID_MCP_CONFIG",
			msg:  "transport type must be stdio, http, or sse",
		}
	}
	path := r.mcpCatalogPath()
	if path == "" {
		return protocol.MachineMCPCatalogResponse{}, &mcpCatalogError{code: "ERR_MCP_CATALOG_UNAVAILABLE", msg: "no configDir configured for mcp.json"}
	}
	mergedPATH := r.effectiveMergedPATH()

	r.mcpCatalog.mu.Lock()
	defer r.mcpCatalog.mu.Unlock()

	top, rawServers, _, _, err := readRawMCPDocLocked(path)
	if err != nil {
		return protocol.MachineMCPCatalogResponse{}, err
	}

	var existing mcpJSONEntry
	if prevRaw, ok := rawServers[name]; ok {
		_ = json.Unmarshal(prevRaw, &existing)
	}
	existingTransport, _ := classifyMCPTransport(existing)

	nextEntry := mcpJSONEntry{
		Type:     string(transport),
		Disabled: !req.Enabled,
		Enabled:  nil,
	}

	switch transport {
	case protocol.MachineMCPTransportStdio:
		cmd := strings.TrimSpace(req.Command)
		if cmd == "" {
			return protocol.MachineMCPCatalogResponse{}, &mcpCatalogError{
				code: "ERR_INVALID_MCP_CONFIG",
				msg:  "command is required for stdio MCP server",
			}
		}
		var baseEnv map[string]string
		if existingTransport == protocol.MachineMCPTransportStdio {
			baseEnv = existing.Env
		}
		mergedEnv, err := mergeMCPSecretMap(baseEnv, req.DeleteEnvKeys, req.SetEnv, "env")
		if err != nil {
			return protocol.MachineMCPCatalogResponse{}, err
		}
		nextEntry.Command = cmd
		if len(req.Args) > 0 {
			nextEntry.Args = append([]string(nil), req.Args...)
		}
		nextEntry.Env = mergedEnv

	case protocol.MachineMCPTransportHTTP, protocol.MachineMCPTransportSSE:
		cleanURL, err := validateMCPHTTPURL(req.URL)
		if err != nil {
			return protocol.MachineMCPCatalogResponse{}, err
		}
		var baseHeaders map[string]string
		if existingTransport == protocol.MachineMCPTransportHTTP || existingTransport == protocol.MachineMCPTransportSSE {
			baseHeaders = existing.Headers
		}
		mergedHeaders, err := mergeMCPSecretMap(baseHeaders, req.DeleteHeaderKeys, req.SetHeaders, "header")
		if err != nil {
			return protocol.MachineMCPCatalogResponse{}, err
		}
		nextEntry.URL = cleanURL
		nextEntry.Headers = mergedHeaders
	}

	encoded, err := json.Marshal(nextEntry)
	if err != nil {
		return protocol.MachineMCPCatalogResponse{}, err
	}
	rawServers[name] = encoded

	fi, err := writeRawMCPDocAtomicLocked(path, top, rawServers)
	if err != nil {
		return protocol.MachineMCPCatalogResponse{}, err
	}
	acpServers, availNames, views := buildCatalogViewsAndACP(rawServers, mergedPATH)
	r.mcpCatalog.updateCacheLocked(path, mergedPATH, fi, acpServers, availNames)
	return protocol.MachineMCPCatalogResponse{
		MachineID:     r.cfg.MachineID,
		ConfigPath:    sanitizeMCPConfigPath(path),
		Servers:       views,
		AvailableMCPs: availNames,
	}, nil
}

func parseImportMCPJSON(rawJSON string) (map[string]mcpJSONEntry, error) {
	if len(rawJSON) > protocol.MaxImportMCPJSONBytes {
		return nil, &mcpCatalogError{
			code: "ERR_INVALID_MCP_CONFIG",
			msg:  fmt.Sprintf("JSON payload exceeds %d bytes", protocol.MaxImportMCPJSONBytes),
		}
	}
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" {
		return nil, &mcpCatalogError{
			code: "ERR_INVALID_MCP_CONFIG",
			msg:  "JSON payload is empty",
		}
	}
	candidate := trimmed
	if !strings.HasPrefix(candidate, "{") {
		// Convenience wrapper for pasted README snippets like `"blender": { "command": "uvx", ... },`
		candidate = "{" + strings.TrimRight(candidate, " \t\r\n,") + "}"
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(candidate), &top); err != nil {
		return nil, &mcpCatalogError{
			code: "ERR_INVALID_MCP_CONFIG",
			msg:  sanitizeMCPJSONError(err),
		}
	}
	if len(top) == 0 {
		return nil, &mcpCatalogError{
			code: "ERR_INVALID_MCP_CONFIG",
			msg:  "no MCP servers found in JSON",
		}
	}

	entriesRaw := top
	if nested, hasContainer := top["mcpServers"]; hasContainer {
		var container map[string]json.RawMessage
		if err := json.Unmarshal(nested, &container); err != nil {
			return nil, &mcpCatalogError{
				code: "ERR_INVALID_MCP_CONFIG",
				msg:  "mcpServers must be a JSON object",
			}
		}
		entriesRaw = container
	}
	if len(entriesRaw) == 0 {
		return nil, &mcpCatalogError{
			code: "ERR_INVALID_MCP_CONFIG",
			msg:  "no MCP servers found in JSON",
		}
	}

	// Validate all imported entries atomically before mutating anything on disk.
	names := make([]string, 0, len(entriesRaw))
	for name := range entriesRaw {
		names = append(names, name)
	}
	sort.Strings(names)

	validated := make(map[string]mcpJSONEntry, len(entriesRaw))
	for _, name := range names {
		if !protocol.IsValidMCPName(name) {
			return nil, &mcpCatalogError{
				code: "ERR_INVALID_MCP_NAME",
				msg:  fmt.Sprintf("invalid or reserved MCP server name %q", name),
			}
		}
		rawEntry := strings.TrimSpace(string(entriesRaw[name]))
		if !strings.HasPrefix(rawEntry, "{") {
			return nil, &mcpCatalogError{
				code: "ERR_INVALID_MCP_CONFIG",
				msg:  fmt.Sprintf("MCP server %q must be a JSON object", name),
			}
		}
		var entry mcpJSONEntry
		if err := json.Unmarshal(entriesRaw[name], &entry); err != nil {
			return nil, &mcpCatalogError{
				code: "ERR_INVALID_MCP_CONFIG",
				msg:  fmt.Sprintf("MCP server %q: %s", name, sanitizeMCPJSONError(err)),
			}
		}
		transport, ok := classifyMCPTransport(entry)
		if !ok {
			return nil, &mcpCatalogError{
				code: "ERR_INVALID_MCP_CONFIG",
				msg:  fmt.Sprintf("MCP server %q has unsupported transport type", name),
			}
		}
		canonical := mcpJSONEntry{
			Type:     string(transport),
			Disabled: !isMCPEntryEnabled(entry),
			Enabled:  nil,
		}
		switch transport {
		case protocol.MachineMCPTransportStdio:
			cmd := strings.TrimSpace(entry.Command)
			if cmd == "" {
				return nil, &mcpCatalogError{
					code: "ERR_INVALID_MCP_CONFIG",
					msg:  fmt.Sprintf("MCP server %q requires a non-empty command", name),
				}
			}
			envMap, err := normalizeImportedSecretMap(entry.Env, "env")
			if err != nil {
				return nil, err
			}
			canonical.Command = cmd
			if len(entry.Args) > 0 {
				canonical.Args = append([]string(nil), entry.Args...)
			}
			canonical.Env = envMap
		case protocol.MachineMCPTransportHTTP, protocol.MachineMCPTransportSSE:
			cleanURL, err := validateMCPHTTPURL(entry.URL)
			if err != nil {
				return nil, err
			}
			headerMap, err := normalizeImportedSecretMap(entry.Headers, "header")
			if err != nil {
				return nil, err
			}
			canonical.URL = cleanURL
			canonical.Headers = headerMap
		}
		validated[name] = canonical
	}
	return validated, nil
}

// ImportMCPServers parses and validates all servers in rawJSON atomically, merges them into
// <configDir>/mcp.json while preserving untouched sibling entries, and returns the updated catalog view.
func (r *Runner) ImportMCPServers(rawJSON string) (protocol.MachineMCPCatalogResponse, error) {
	imported, err := parseImportMCPJSON(rawJSON)
	if err != nil {
		return protocol.MachineMCPCatalogResponse{}, err
	}
	path := r.mcpCatalogPath()
	if path == "" {
		return protocol.MachineMCPCatalogResponse{}, &mcpCatalogError{code: "ERR_MCP_CATALOG_UNAVAILABLE", msg: "no configDir configured for mcp.json"}
	}
	mergedPATH := r.effectiveMergedPATH()

	r.mcpCatalog.mu.Lock()
	defer r.mcpCatalog.mu.Unlock()

	top, rawServers, _, _, err := readRawMCPDocLocked(path)
	if err != nil {
		return protocol.MachineMCPCatalogResponse{}, err
	}
	for name, entry := range imported {
		encoded, mErr := json.Marshal(entry)
		if mErr != nil {
			return protocol.MachineMCPCatalogResponse{}, mErr
		}
		rawServers[name] = encoded
	}

	fi, err := writeRawMCPDocAtomicLocked(path, top, rawServers)
	if err != nil {
		return protocol.MachineMCPCatalogResponse{}, err
	}
	acpServers, availNames, views := buildCatalogViewsAndACP(rawServers, mergedPATH)
	r.mcpCatalog.updateCacheLocked(path, mergedPATH, fi, acpServers, availNames)
	return protocol.MachineMCPCatalogResponse{
		MachineID:     r.cfg.MachineID,
		ConfigPath:    sanitizeMCPConfigPath(path),
		Servers:       views,
		AvailableMCPs: availNames,
	}, nil
}

// DeleteMCPServer removes a single server entry from <configDir>/mcp.json atomically,
// preserving all other sibling entries on disk.
func (r *Runner) DeleteMCPServer(name string) (protocol.MachineMCPCatalogResponse, error) {
	if !protocol.IsValidMCPName(name) {
		return protocol.MachineMCPCatalogResponse{}, &mcpCatalogError{
			code: "ERR_INVALID_MCP_NAME",
			msg:  "invalid or reserved MCP server name",
		}
	}
	path := r.mcpCatalogPath()
	if path == "" {
		return protocol.MachineMCPCatalogResponse{}, &mcpCatalogError{code: "ERR_MCP_CATALOG_UNAVAILABLE", msg: "no configDir configured for mcp.json"}
	}
	mergedPATH := r.effectiveMergedPATH()

	r.mcpCatalog.mu.Lock()
	defer r.mcpCatalog.mu.Unlock()

	top, rawServers, fi, exists, err := readRawMCPDocLocked(path)
	if err != nil {
		return protocol.MachineMCPCatalogResponse{}, err
	}
	if _, found := rawServers[name]; found {
		delete(rawServers, name)
		fi, err = writeRawMCPDocAtomicLocked(path, top, rawServers)
		if err != nil {
			return protocol.MachineMCPCatalogResponse{}, err
		}
		exists = true
	}
	acpServers, availNames, views := buildCatalogViewsAndACP(rawServers, mergedPATH)
	if exists {
		r.mcpCatalog.updateCacheLocked(path, mergedPATH, fi, acpServers, availNames)
	} else {
		r.mcpCatalog.updateCacheLocked(path, mergedPATH, nil, nil, nil)
	}
	return protocol.MachineMCPCatalogResponse{
		MachineID:     r.cfg.MachineID,
		ConfigPath:    sanitizeMCPConfigPath(path),
		Servers:       views,
		AvailableMCPs: availNames,
	}, nil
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
			c.updateCacheLocked(path, mergedPATH, nil, nil, nil)
			return nil, nil, nil
		}
		return nil, nil, err
	}
	if fi.IsDir() {
		return nil, nil, &mcpCatalogError{code: "ERR_INVALID_MCP_CONFIG", msg: "mcp.json path is a directory"}
	}
	mtime := fi.ModTime().UnixNano()
	size := fi.Size()
	if c.hasStat && c.cachedPath == path && c.cachedMergedPATH == mergedPATH && c.mtimeNano == mtime && c.size == size {
		return c.servers, append([]string(nil), c.names...), nil
	}

	_, rawServers, fi, exists, err := readRawMCPDocLocked(path)
	if err != nil {
		return nil, nil, err
	}
	if !exists {
		c.updateCacheLocked(path, mergedPATH, nil, nil, nil)
		return nil, nil, nil
	}

	servers, names, _ := buildCatalogViewsAndACP(rawServers, mergedPATH)
	c.updateCacheLocked(path, mergedPATH, fi, servers, names)
	return c.servers, append([]string(nil), c.names...), nil
}

func buildExternalACPMCPServer(name string, entry mcpJSONEntry, mergedPATH string) (acp.McpServer, bool) {
	transport, ok := classifyMCPTransport(entry)
	if !ok {
		return acp.McpServer{}, false
	}

	switch transport {
	case protocol.MachineMCPTransportSSE:
		u, err := validateMCPHTTPURL(entry.URL)
		if err != nil {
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

	case protocol.MachineMCPTransportHTTP:
		u, err := validateMCPHTTPURL(entry.URL)
		if err != nil {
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

	case protocol.MachineMCPTransportStdio:
		cmd := strings.TrimSpace(entry.Command)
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
