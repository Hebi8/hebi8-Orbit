package protocol

import (
	"regexp"
	"sort"
	"strings"
)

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
