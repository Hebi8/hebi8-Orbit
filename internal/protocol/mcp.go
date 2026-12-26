package protocol

import (
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Runner RPC operations for per-machine local MCP catalog (<configDir>/mcp.json) management.
const (
	RPCGetMCPCatalog    = "get_mcp_catalog"
	RPCUpsertMCPServer  = "upsert_mcp_server"
	RPCImportMCPServers = "import_mcp_servers"
	RPCDeleteMCPServer  = "delete_mcp_server"

	MaxImportMCPJSONBytes = 64 * 1024
)

// MachineMCPTransport defines supported transport modes for per-machine external MCP entries.
type MachineMCPTransport string

const (
	MachineMCPTransportStdio MachineMCPTransport = "stdio"
	MachineMCPTransportHTTP  MachineMCPTransport = "http"
	MachineMCPTransportSSE   MachineMCPTransport = "sse"
)

var AllMachineMCPTransports = []MachineMCPTransport{
	MachineMCPTransportStdio,
	MachineMCPTransportHTTP,
	MachineMCPTransportSSE,
}

func (v MachineMCPTransport) IsValid() bool { return slices.Contains(AllMachineMCPTransports, v) }

// MachineMCPServerView exposes sanitized metadata for one configured external MCP server on a machine.
// Secret values in env/headers NEVER leave the Runner; only sorted key names cross the wire.
type MachineMCPServerView struct {
	Name       string              `json:"name"`
	Type       MachineMCPTransport `json:"type"`
	Enabled    bool                `json:"enabled"`
	Command    string              `json:"command,omitempty"`
	Args       []string            `json:"args,omitempty"`
	URL        string              `json:"url,omitempty"`
	EnvKeys    []string            `json:"envKeys,omitempty"`
	HeaderKeys []string            `json:"headerKeys,omitempty"`
}

// MachineMCPCatalogResponse returns a machine's local mcp.json catalog view without secret values.
type MachineMCPCatalogResponse struct {
	MachineID     string                 `json:"machineId"`
	ConfigPath    string                 `json:"configPath,omitempty"`
	Servers       []MachineMCPServerView `json:"servers"`
	AvailableMCPs []string               `json:"availableMcps"`
}

// UpsertMachineMCPRequest creates or updates one external MCP server entry in a machine's local mcp.json.
// SetEnv / SetHeaders are write-only overlays merged onto preserved on-disk secrets after applying deletions.
type UpsertMachineMCPRequest struct {
	Type             MachineMCPTransport `json:"type"`
	Enabled          bool                `json:"enabled"`
	Command          string              `json:"command,omitempty"`
	Args             []string            `json:"args,omitempty"`
	URL              string              `json:"url,omitempty"`
	SetEnv           map[string]string   `json:"setEnv,omitempty"`
	DeleteEnvKeys    []string            `json:"deleteEnvKeys,omitempty"`
	SetHeaders       map[string]string   `json:"setHeaders,omitempty"`
	DeleteHeaderKeys []string            `json:"deleteHeaderKeys,omitempty"`
}

// ImportMachineMCPsRequest imports one or more MCP server entries from a pasted JSON snippet.
type ImportMachineMCPsRequest struct {
	RawJSON string `json:"rawJson"`
}

var (
	validMCPNameRe     = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	reservedOrbitHexRe = regexp.MustCompile(`^orbit[0-9a-f]{8}$`)
)

// IsReservedMCPName reports whether name collides with Orbit's built-in MCP server names
// ("orbit" or "orbit" followed by 8 lowercase hex characters).
func IsReservedMCPName(name string) bool {
	s := strings.TrimSpace(name)
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	return lower == "orbit" || reservedOrbitHexRe.MatchString(lower)
}

// IsValidMCPName reports whether name is a valid, non-reserved external MCP server name.
func IsValidMCPName(name string) bool {
	if !validMCPNameRe.MatchString(name) {
		return false
	}
	return !IsReservedMCPName(name)
}

// NormalizeMCPNames trims, validates, deduplicates (exact case-preserving match), and sorts
// external MCP server names. Invalid or reserved names are dropped. Returns nil when empty.
func NormalizeMCPNames(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		name := strings.TrimSpace(item)
		if name == "" || !IsValidMCPName(name) {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

// NormalizeMCPNamesCSV parses a comma-separated list of MCP server names into canonical sorted form.
func NormalizeMCPNamesCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	return NormalizeMCPNames(strings.Split(raw, ","))
}

// FormatMCPNamesCSV formats a list of MCP server names into a canonical sorted comma-separated string.
func FormatMCPNamesCSV(names []string) string {
	norm := NormalizeMCPNames(names)
	if len(norm) == 0 {
		return ""
	}
	return strings.Join(norm, ",")
}
