package protocol

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

const (
	RPCHandoverPrepare  = "hub_handover_prepare"
	RPCHandoverActivate = "hub_handover_activate"
	RPCHandoverRollback = "hub_handover_rollback"
)

type HubHandoverRequest struct {
	TargetMachineID string `json:"targetMachineId"`
	DryRun          bool   `json:"dryRun,omitempty"`
}
type HandoverBlocker struct {
	TaskID string `json:"taskId"`
	Title  string `json:"title"`
	State  string `json:"state"`
}
type HubHandoverResponse struct {
	Ready           bool              `json:"ready"`
	TargetMachineID string            `json:"targetMachineId"`
	HandoverID      string            `json:"handoverId,omitempty"`
	NewHubURL       string            `json:"newHubUrl,omitempty"`
	Reason          string            `json:"reason,omitempty"`
	Blockers        []HandoverBlocker `json:"blockers,omitempty"`
}
type HubMigratedFrame struct {
	Type            RunnerWSMessageType `json:"type"`
	HandoverID      string              `json:"handoverId"`
	TargetMachineID string              `json:"targetMachineId"`
	NewHubURL       string              `json:"newHubUrl"`
}

// MigrationOrigin accepts HTTPS origins and local loopback test/development listeners.
func MigrationOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.RawPath != "" || (u.Scheme != "https" && !(u.Scheme == "http" && (net.ParseIP(u.Hostname()).IsLoopback() || u.Hostname() == "localhost"))) {
		return "", fmt.Errorf("invalid migration origin")
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}
