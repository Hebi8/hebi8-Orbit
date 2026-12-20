package protocol

// ReleaseAsset is one downloadable GitHub Release artifact.
type ReleaseAsset struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
}
type ReleaseInfo struct {
	Tag          string         `json:"tag"`
	Version      string         `json:"version"`
	PublishedAt  string         `json:"publishedAt"`
	HTMLURL      string         `json:"htmlUrl"`
	Notes        string         `json:"notes"`
	Assets       []ReleaseAsset `json:"assets"`
	ChecksumsURL string         `json:"checksumsUrl"`
	CheckedAt    int64          `json:"checkedAt"`
	Error        string         `json:"error,omitempty"`
}
type NodeUpdateKind string

const (
	UpdateKindHub     NodeUpdateKind = "hub"
	UpdateKindRunner  NodeUpdateKind = "runner"
	UpdateKindDesktop NodeUpdateKind = "desktop"
)

var AllNodeUpdateKinds = []NodeUpdateKind{UpdateKindHub, UpdateKindRunner, UpdateKindDesktop}

type UpdateTarget string

const (
	UpdateTargetAll     UpdateTarget = "all"
	UpdateTargetHub     UpdateTarget = "hub"
	UpdateTargetMachine UpdateTarget = "machine"
	UpdateTargetFailed  UpdateTarget = "failed"
)

var AllUpdateTargets = []UpdateTarget{UpdateTargetAll, UpdateTargetHub, UpdateTargetMachine, UpdateTargetFailed}

type NodeUpdateState string

const (
	UpdateIdle        NodeUpdateState = "idle"
	UpdateChecking    NodeUpdateState = "checking"
	UpdateDownloading NodeUpdateState = "downloading"
	UpdateVerifying   NodeUpdateState = "verifying"
	UpdateInstalling  NodeUpdateState = "installing"
	UpdateRestarting  NodeUpdateState = "restarting"
	UpdateSucceeded   NodeUpdateState = "succeeded"
	UpdatePartial     NodeUpdateState = "partial" // Aggregate fleet result only.
	UpdateFailed      NodeUpdateState = "failed"
	UpdateUpToDate    NodeUpdateState = "up_to_date"
	UpdateUnsupported NodeUpdateState = "unsupported"
)

var AllNodeUpdateStates = []NodeUpdateState{UpdateIdle, UpdateChecking, UpdateDownloading, UpdateVerifying, UpdateInstalling, UpdateRestarting, UpdateSucceeded, UpdatePartial, UpdateFailed, UpdateUpToDate, UpdateUnsupported}

type NodeUpdateStatus struct {
	MachineID       string          `json:"machineId"`
	DisplayName     string          `json:"displayName"`
	Kind            NodeUpdateKind  `json:"kind"`
	CurrentVersion  string          `json:"currentVersion"`
	TargetVersion   string          `json:"targetVersion,omitempty"`
	OS              string          `json:"os"`
	Arch            string          `json:"arch"`
	Online          bool            `json:"online"`
	UpdateAvailable bool            `json:"updateAvailable"`
	CanSelfUpdate   bool            `json:"canSelfUpdate"`
	AppBundle       bool            `json:"appBundle,omitempty"`
	State           NodeUpdateState `json:"state"`
	Detail          string          `json:"detail,omitempty"`
	UpdatedAt       int64           `json:"updatedAt"`
	IsPrimaryHub    bool            `json:"isPrimaryHub"`
}
type UpdateConfig struct {
	AutoCheck            bool   `json:"autoCheck"`
	CheckIntervalMinutes int    `json:"checkIntervalMinutes"`
	Repo                 string `json:"repo"`
	Channel              string `json:"channel"`
}
type FleetUpdateJobStatus struct {
	// Omit before selection. An empty array confirms no machines were eligible.
	MachineIDs   []string          `json:"machineIds,omitzero"`
	HubMachineID string            `json:"hubMachineId,omitempty"`
	Failures     map[string]string `json:"failures,omitempty"`
	ID           string            `json:"id"`
	Target       UpdateTarget      `json:"target"`
	MachineID    string            `json:"machineId,omitempty"`
	Version      string            `json:"version"`
	State        NodeUpdateState   `json:"state"`
	StartedAt    int64             `json:"startedAt"`
	UpdatedAt    int64             `json:"updatedAt"`
	Detail       string            `json:"detail,omitempty"`
}
type FleetUpdateStatusResponse struct {
	History    []FleetUpdateJobStatus `json:"history,omitempty"`
	HubVersion string                 `json:"hubVersion"`
	HubOS      string                 `json:"hubOs"`
	HubArch    string                 `json:"hubArch"`
	Latest     *ReleaseInfo           `json:"latest"`
	Config     UpdateConfig           `json:"config"`
	Nodes      []NodeUpdateStatus     `json:"nodes"`
	FleetJob   *FleetUpdateJobStatus  `json:"fleetJob"`
}
type TriggerUpdateRequest struct {
	RetryJobID string       `json:"retryJobId,omitempty"`
	Target     UpdateTarget `json:"target"`
	MachineID  string       `json:"machineId,omitempty"`
	Version    string       `json:"version,omitempty"`
}
type TriggerUpdateResponse struct {
	Job FleetUpdateJobStatus `json:"job"`
}
type DesktopUpdateStatus struct {
	CurrentVersion string          `json:"currentVersion"`
	OS             string          `json:"os"`
	Arch           string          `json:"arch"`
	BundlePath     string          `json:"bundlePath,omitempty"`
	LocalRunnerID  *string         `json:"localRunnerId"`
	CanSelfUpdate  bool            `json:"canSelfUpdate"`
	State          NodeUpdateState `json:"state"`
	Detail         string          `json:"detail,omitempty"`
	UpdatedAt      int64           `json:"updatedAt"`
}

// RunnerUpdateProgressFrame reports update phases before the final RPC acknowledgement.
type RunnerUpdateProgressFrame struct {
	JobID   string              `json:"jobId,omitempty"`
	Type    RunnerWSMessageType `json:"type"`
	Version string              `json:"version"`
	State   NodeUpdateState     `json:"state"`
	Detail  string              `json:"detail,omitempty"`
}
