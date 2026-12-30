package protocol

import (
	"encoding/json"
	"slices"
)

//go:generate go run ../../cmd/gen-ts -out ../../web/src/generated/protocol.ts

// APIError is the uniform error response envelope returned by orbit-hub.
type APIError struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

// ResourceState describes the probed state of an exclusive machine resource.
type ResourceState struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// ProjectEnvVar defines one project-level shared environment variable.
type ProjectEnvVar struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Secret bool   `json:"secret,omitempty"`
}

// LocationRuntimeState describes live filesystem / Git status probed on a location's host machine.
type LocationRuntimeState struct {
	Exists    bool   `json:"exists"`
	IsGit     bool   `json:"isGit"`
	Branch    string `json:"branch,omitempty"`
	HeadSHA   string `json:"headSha,omitempty"`
	Dirty     bool   `json:"dirty,omitempty"`
	Ahead     int    `json:"ahead,omitempty"`
	Behind    int    `json:"behind,omitempty"`
	CheckedAt int64  `json:"checkedAt,omitempty"`
}

// ProjectLocationView represents one explicit directory binding on a device under a ProjectPart.
type ProjectLocationView struct {
	LocationID string                `json:"locationId"`
	PartID     string                `json:"partId"`
	MachineID  string                `json:"machineId"`
	AbsPath    string                `json:"absPath"`
	IsDefault  bool                  `json:"isDefault"`
	Isolation  LocationIsolation     `json:"isolation"`
	Runtime    *LocationRuntimeState `json:"runtime,omitempty"`
	CreatedAt  int64                 `json:"createdAt"`
	UpdatedAt  int64                 `json:"updatedAt"`
}

// ProjectSuggestionView represents an optional shallow-scanned Git repo recommendation on another machine.
type ProjectSuggestionView struct {
	PartID       string `json:"partId"`
	MachineID    string `json:"machineId"`
	AbsPath      string `json:"absPath"`
	Branch       string `json:"branch,omitempty"`
	RepoIdentity string `json:"repoIdentity,omitempty"`
}

// ProjectPartView represents one logical component (Git repo or plain folder) inside a Project.
type ProjectPartView struct {
	PartID       string                  `json:"partId"`
	ProjectID    string                  `json:"projectId"`
	Name         string                  `json:"name"`
	Kind         ProjectPartKind         `json:"kind"`
	RepoIdentity string                  `json:"repoIdentity,omitempty"`
	SortOrder    int                     `json:"sortOrder"`
	Locations    []ProjectLocationView   `json:"locations"`
	Suggestions  []ProjectSuggestionView `json:"suggestions,omitempty"`
}

// ProjectView is the read model for a logical project in bootstrap & lists.
type ProjectView struct {
	ProjectID         string                         `json:"projectId"`
	DisplayName       string                         `json:"displayName"`
	RepoIdentity      string                         `json:"repoIdentity"`
	DefaultBranch     string                         `json:"defaultBranch"`
	MirrorBarePath    string                         `json:"mirrorBarePath"`
	DefaultCapability string                         `json:"defaultCapability"`
	DefaultAdapter    Adapter                        `json:"defaultAdapter"`
	IDEScheme         IDEScheme                      `json:"ideScheme"`
	SystemPrompt      string                         `json:"systemPrompt,omitempty"`
	SharedEnv         []ProjectEnvVar                `json:"sharedEnv,omitempty"`
	Parts             []ProjectPartView              `json:"parts,omitempty"`
	Anchors           map[string]ProjectAnchorConfig `json:"anchors"`
	ActiveTaskCount   int                            `json:"activeTaskCount"`
	BlockedTaskCount  int                            `json:"blockedTaskCount"`
	Archived          bool                           `json:"archived"`
	Source            ProjectSource                  `json:"source,omitempty"`
	UpdatedAt         int64                          `json:"updatedAt"`
}

// QuotaWindow describes one rate-limit window (e.g. 5h or 7d) for an agent adapter or model group.
type QuotaWindow struct {
	Window           string   `json:"window"`
	Label            string   `json:"label,omitempty"`
	Group            string   `json:"group,omitempty"`
	ModelHints       []string `json:"modelHints,omitempty"`
	UsedPercent      float64  `json:"usedPercent"`
	RemainingPercent float64  `json:"remainingPercent"`
	ResetsAt         int64    `json:"resetsAt,omitempty"`
}

// AgentQuotaSnapshot captures real usage quota windows collected on a Runner for one adapter.
type AgentQuotaSnapshot struct {
	Adapter   Adapter       `json:"adapter"`
	Available bool          `json:"available"`
	Windows   []QuotaWindow `json:"windows,omitempty"`
	FetchedAt int64         `json:"fetchedAt"`
	Error     string        `json:"error,omitempty"`
}

// RunnerSpoolView combines the last Runner sample with live Hub approval counts.
type RunnerSpoolView struct {
	MachineID              string `json:"machineId"`
	Connected              bool   `json:"connected"`
	SampledAt              *int64 `json:"sampledAt,omitempty"`
	BusSpoolPending        *int   `json:"busSpoolPending,omitempty"`
	OutboxPending          *int   `json:"outboxPending,omitempty"`
	UncertainApprovalCount int    `json:"uncertainApprovalCount"`
}

// MachineView is the runtime view of a registered machine.
type MachineView struct {
	MachineID          string                   `json:"machineId"`
	Hostname           string                   `json:"hostname,omitempty"`
	DisplayName        string                   `json:"displayName"`
	DisplayAlias       string                   `json:"displayAlias,omitempty"`
	Role               MachineRole              `json:"role,omitempty"`
	OS                 string                   `json:"os,omitempty"`
	AllowedRoots       []string                 `json:"allowedRoots,omitempty"`
	Source             MachineSource            `json:"source,omitempty"`
	HasCredentials     bool                     `json:"hasCredentials,omitempty"`
	TransportMode      TransportMode            `json:"transportMode"`
	TailscaleHost      string                   `json:"tailscaleHost,omitempty"`
	SSHAlias           string                   `json:"sshAlias,omitempty"`
	Status             MachineStatus            `json:"status"`
	Capabilities       []string                 `json:"capabilities"`
	RunnerCapabilities []string                 `json:"runnerCapabilities,omitempty"`
	Adapters           []Adapter                `json:"adapters,omitempty"`
	AvailableMCPs      []string                 `json:"availableMcps,omitempty"`
	Agents             []AgentProbe             `json:"agents,omitempty"`
	AgentQuotas        []AgentQuotaSnapshot     `json:"agentQuotas,omitempty"`
	LockedFields       []string                 `json:"lockedFields,omitempty"`
	Resources          map[string]ResourceState `json:"resources"`
	RunnerVersion      string                   `json:"runnerVersion,omitempty"`
	LastSeenAt         *int64                   `json:"lastSeenAt,omitempty"`
	LatencyMs          int64                    `json:"latencyMs,omitempty"`
	Spool              *RunnerSpoolView         `json:"spool,omitempty"`
	Armed              bool                     `json:"armed,omitempty"`
	ArmExpiresAt       int64                    `json:"armExpiresAt,omitempty"`
	UpdatedAt          int64                    `json:"updatedAt"`
}

// HubHostView identifies the serving Hub independently of the execution registry.
type HubHostView struct {
	MachineID     string      `json:"machineId"`
	DisplayName   string      `json:"displayName"`
	DisplayAlias  string      `json:"displayAlias,omitempty"`
	Hostname      string      `json:"hostname,omitempty"`
	OS            string      `json:"os"`
	Arch          string      `json:"arch"`
	HubVersion    string      `json:"hubVersion,omitempty"`
	Mode          HubHostMode `json:"mode"`
	HubOrigin     string      `json:"hubOrigin,omitempty"`
	CanSelfUpdate bool        `json:"canSelfUpdate"`
}

// SetupStatusView summarizes onboarding readiness and sharing status in bootstrap.
type SetupStatusView struct {
	NeedsOnboarding     bool         `json:"needsOnboarding"`
	ReadyAgents         int          `json:"readyAgents"`
	OnlineMachines      int          `json:"onlineMachines"`
	CurrentMachineID    string       `json:"currentMachineId,omitempty"`
	CurrentClientID     string       `json:"currentClientId,omitempty"`
	DiscoveryID         string       `json:"discoveryId,omitempty"`
	DutyPriority        []string     `json:"dutyPriority,omitempty"`
	ActiveDutyMachineID string       `json:"activeDutyMachineId,omitempty"`
	HubOrigin           string       `json:"hubOrigin,omitempty"`
	PreferredIDE        IDEScheme    `json:"preferredIde,omitempty"`
	TailscaleAvailable  bool         `json:"tailscaleAvailable"`
	TailscaleShared     bool         `json:"tailscaleShared"`
	TailscaleOrigin     string       `json:"tailscaleOrigin,omitempty"`
	HubHost             *HubHostView `json:"hubHost,omitempty"`
}

// InboxItemView represents an open or historical low-noise inbox card.
type InboxItemView struct {
	InboxID          string        `json:"inboxId"`
	ProjectID        string        `json:"projectId"`
	TaskID           string        `json:"taskId,omitempty"`
	ReadyVersion     int64         `json:"readyVersion,omitempty"`
	SeenReadyVersion int64         `json:"seenReadyVersion,omitempty"`
	Category         InboxCategory `json:"category"`
	RefID            string        `json:"refId"`
	Title            string        `json:"title"`
	Summary          string        `json:"summary"`
	Priority         int           `json:"priority"`
	State            InboxState    `json:"state"`
	CreatedAt        int64         `json:"createdAt"`
	UpdatedAt        int64         `json:"updatedAt"`
	ResolvedAt       *int64        `json:"resolvedAt,omitempty"`
}

// BootstrapResponse is captured in a single read-only SQLite transaction.
type BootstrapResponse struct {
	WorkspaceName     string                            `json:"workspaceName,omitempty"`
	Setup             *SetupStatusView                  `json:"setup,omitempty"`
	VoiceSettings     *VoiceSettingsView                `json:"voiceSettings,omitempty"`
	CompanionSettings *CompanionSettingsView            `json:"companionSettings,omitempty"`
	Hebi8MainTaskID   string                            `json:"hebi8MainTaskId,omitempty"`
	Projects          []ProjectView                     `json:"projects"`
	Machines          []MachineView                     `json:"machines"`
	AgentDefaults     map[string]GlobalAgentDefaultView `json:"agentDefaults,omitempty"`
	OpenInboxItems    []InboxItemView                   `json:"openInboxItems"`
	ActiveTasks       []TaskSummary                     `json:"activeTasks"`
	SeenTasks         map[string]int64                  `json:"seenTasks,omitempty"`
	SeenEvents        map[string]SeenEventCursor        `json:"seenEvents,omitempty"`
	PAThreads         []PAThread                        `json:"paThreads"`
	PAState           PAStateView                       `json:"paState"`
	BusEnabled        *bool                             `json:"busEnabled,omitempty"`
	SnapshotSeq       int64                             `json:"snapshotSeq"`
}

// BlobManifestItem references a content-addressed attachment blob.
type BlobManifestItem struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// DeliveryManifest captures immutable stats & artifact references for a delivery.
type DeliveryManifest struct {
	FilesChanged   int                `json:"filesChanged"`
	Insertions     int                `json:"insertions"`
	Deletions      int                `json:"deletions"`
	Blobs          []BlobManifestItem `json:"blobs,omitempty"`
	RyugiArtifacts []string           `json:"ryugiArtifacts,omitempty"`
	WorktreePath   string             `json:"worktreePath,omitempty"`
}

// RyugiBindingView represents a registered frozen Ryugi artifact view.
type RyugiBindingView struct {
	BindingID          string `json:"bindingId"`
	DeliveryID         string `json:"deliveryId"`
	ProjectID          string `json:"projectId"`
	TaskID             string `json:"taskId"`
	FrozenProjectDir   string `json:"frozenProjectDir"`
	ArtifactLocator    string `json:"artifactLocator"`
	DerivedArtifactID  string `json:"derivedArtifactId"`
	OpenURL            string `json:"openUrl"`
	LastThreadReceipt  string `json:"lastThreadReceipt,omitempty"`
	LastChangesReceipt string `json:"lastChangesReceipt,omitempty"`
	Active             bool   `json:"active"`
	CreatedAt          int64  `json:"createdAt"`
	UpdatedAt          int64  `json:"updatedAt"`
}

// AnnotationAnchor describes either a Diff line-range anchor or a Ryugi artifact anchor.
type AnnotationAnchor struct {
	// Diff fields
	Path          string `json:"path,omitempty"`
	Side          string `json:"side,omitempty"`
	StartLine     int    `json:"startLine,omitempty"`
	EndLine       int    `json:"endLine,omitempty"`
	ContextBefore string `json:"contextBefore,omitempty"`
	ContextAfter  string `json:"contextAfter,omitempty"`
	BaseSHA       string `json:"baseSha,omitempty"`
	HeadSHA       string `json:"headSha,omitempty"`
	// Ryugi fields
	Artifact  string `json:"artifact,omitempty"`
	Section   string `json:"section,omitempty"`
	ThreadID  string `json:"threadId,omitempty"`
	BlockID   string `json:"blockId,omitempty"`
	Quote     string `json:"quote,omitempty"`
	ElementID string `json:"elementId,omitempty"`
	Page      string `json:"page,omitempty"`
	Verdict   string `json:"verdict,omitempty"`
}

// AnnotationView represents a unified review annotation from Ryugi or Diff Drawer.
type AnnotationView struct {
	AnnotationID         string           `json:"annotationId"`
	ProjectID            string           `json:"projectId"`
	TaskID               string           `json:"taskId"`
	DeliveryID           string           `json:"deliveryId"`
	Source               AnnotationSource `json:"source"`
	ExternalKey          string           `json:"externalKey,omitempty"`
	Anchor               AnnotationAnchor `json:"anchor"`
	Body                 string           `json:"body"`
	Status               AnnotationStatus `json:"status"`
	TriggeredAttemptID   string           `json:"triggeredAttemptId,omitempty"`
	ResolutionDeliveryID string           `json:"resolutionDeliveryId,omitempty"`
	ResolutionNote       string           `json:"resolutionNote,omitempty"`
	CreatedAt            int64            `json:"createdAt"`
	ResolvedAt           *int64           `json:"resolvedAt,omitempty"`
}

// DeliveryView represents an immutable delivery record.
type DeliveryView struct {
	DeliveryID        string             `json:"deliveryId"`
	ProjectID         string             `json:"projectId"`
	TaskID            string             `json:"taskId"`
	AttemptID         string             `json:"attemptId"`
	SourceMachineID   string             `json:"sourceMachineId"`
	RepoIdentity      string             `json:"repoIdentity"`
	BaseSHA           string             `json:"baseSha"`
	HeadSHA           string             `json:"headSha"`
	GitRef            string             `json:"gitRef"`
	Kind              DeliveryKind       `json:"kind"`
	Summary           string             `json:"summary"`
	Manifest          DeliveryManifest   `json:"manifest"`
	FrozenSnapshotDir string             `json:"frozenSnapshotDir,omitempty"`
	RyugiSyncState    RyugiSyncState     `json:"ryugiSyncState"`
	LateArrival       bool               `json:"lateArrival"`
	Pinned            bool               `json:"pinned"`
	CreatedAt         int64              `json:"createdAt"`
	RyugiBindings     []RyugiBindingView `json:"ryugiBindings,omitempty"`
	OpenAnnotations   int                `json:"openAnnotations"`
}

// FolderChangeItem describes one file modified during an in-place plain-folder attempt.
type FolderChangeItem struct {
	Path       string `json:"path"`
	Kind       string `json:"kind"` // add | mod | del
	Insertions int    `json:"insertions"`
	Deletions  int    `json:"deletions"`
	SizeBytes  int64  `json:"sizeBytes,omitempty"`
}

// FolderChangesSummary captures lightweight before/after changes for a plain-folder execution (no shadow Git).
type FolderChangesSummary struct {
	TotalAdds           int                `json:"totalAdds"`
	TotalDels           int                `json:"totalDels"`
	Files               []FolderChangeItem `json:"files"`
	Promoted            bool               `json:"promoted,omitempty"`
	ConcurrentSharedDir bool               `json:"concurrentSharedDir,omitempty"`
	ConcurrentNotice    string             `json:"concurrentNotice,omitempty"`
}

// PromptAttachment references a user-uploaded media or file blob attached to a prompt turn.
type PromptAttachment struct {
	SHA256    string `json:"sha256"`
	Name      string `json:"name"`
	MimeType  string `json:"mimeType"`
	SizeBytes int64  `json:"sizeBytes"`
}

// ReferencedTaskMeta identifies another conversation referenced by a turn (e.g. in PA).
type ReferencedTaskMeta struct {
	TaskID      string `json:"taskId"`
	Title       string `json:"title"`
	ProjectID   string `json:"projectId"`
	ProjectName string `json:"projectName,omitempty"`
}

// ChildResultMeta carries structured completion metadata when a child session automatically wakes its parent.
type ChildResultMeta struct {
	ChildTaskID           string       `json:"childTaskId"`
	ChildAttemptID        string       `json:"childAttemptId,omitempty"`
	MsgID                 string       `json:"msgId,omitempty"`
	ChildTitle            string       `json:"childTitle"`
	ChildRole             string       `json:"childRole,omitempty"`
	ChildProjectID        string       `json:"childProjectId,omitempty"`
	ChildMachineID        string       `json:"childMachineId,omitempty"`
	ChildWorktreePath     string       `json:"childWorktreePath,omitempty"`
	ChildState            AttemptState `json:"childState"`
	Summary               string       `json:"summary,omitempty"`
	ErrorDetail           string       `json:"errorDetail,omitempty"`
	DeliveryID            string       `json:"deliveryId,omitempty"`
	FilesChanged          int          `json:"filesChanged,omitempty"`
	Insertions            int          `json:"insertions,omitempty"`
	Deletions             int          `json:"deletions,omitempty"`
	ReviewGateState       string       `json:"reviewGateState,omitempty"`
	ReviewerTaskID        string       `json:"reviewerTaskId,omitempty"`
	ReviewRound           int          `json:"reviewRound,omitempty"`
	ArbiterTaskID         string       `json:"arbiterTaskId,omitempty"`
	ArbiterRuling         string       `json:"arbiterRuling,omitempty"`
	ArbiterVerdictSummary string       `json:"arbiterVerdictSummary,omitempty"`
	DisputeSummary        string       `json:"disputeSummary,omitempty"`
	BoundaryViolations    []string     `json:"boundaryViolations,omitempty"`
	DeliveryAnatomy       string       `json:"deliveryAnatomy,omitempty"`
}

// ParentTaskRef summarizes a child task's parent session for breadcrumb and navigation UI.
type ParentTaskRef struct {
	TaskID      string    `json:"taskId"`
	ProjectID   string    `json:"projectId"`
	ProjectName string    `json:"projectName,omitempty"`
	Title       string    `json:"title"`
	State       TaskState `json:"state"`
	IsHebi8Main bool      `json:"isHebi8Main,omitempty"`
}

// ChildTaskView provides rich live status and delivery stats for a delegated child session.
type ChildTaskView struct {
	TaskID               string      `json:"taskId"`
	ProjectID            string      `json:"projectId"`
	ProjectName          string      `json:"projectName,omitempty"`
	ParentTaskID         string      `json:"parentTaskId"`
	AfterTaskID          string      `json:"afterTaskId,omitempty"`
	SettlePolicy         string      `json:"settlePolicy,omitempty"`
	BarrierGroup         string      `json:"barrierGroup,omitempty"`
	DelegatedByAttemptID string      `json:"delegatedByAttemptId,omitempty"`
	DelegatedRole        string      `json:"delegatedRole,omitempty"`
	Title                string      `json:"title"`
	Goal                 string      `json:"goal"`
	State                TaskState   `json:"state"`
	PreferredAdapter     Adapter     `json:"preferredAdapter,omitempty"`
	MachineID            string      `json:"machineId,omitempty"`
	Model                string      `json:"model,omitempty"`
	ActiveAttemptID      string      `json:"activeAttemptId,omitempty"`
	LatestDeliveryID     string      `json:"latestDeliveryId,omitempty"`
	DeliveryCount        int         `json:"deliveryCount"`
	AttemptCount         int         `json:"attemptCount"`
	OpenApprovalCount    int         `json:"openApprovalCount"`
	CurrentStep          string      `json:"currentStep,omitempty"`
	LastMessagePreview   string      `json:"lastMessagePreview,omitempty"`
	ErrorDetail          string      `json:"errorDetail,omitempty"`
	FilesChanged         int         `json:"filesChanged,omitempty"`
	Insertions           int         `json:"insertions,omitempty"`
	Deletions            int         `json:"deletions,omitempty"`
	TokenUsage           *TokenUsage `json:"tokenUsage,omitempty"`
	ColdResetCount       int         `json:"coldResetCount,omitempty"`
	Version              int64       `json:"version"`
	ReadyVersion         int64       `json:"readyVersion"`
	SeenReadyVersion     int64       `json:"seenReadyVersion,omitempty"`
	SeenEventSeq         int64       `json:"seenEventSeq,omitempty"`
	SeenEventID          string      `json:"seenEventId,omitempty"`
	HumanSubscribed      bool        `json:"humanSubscribed,omitempty"`
	HumanUnread          bool        `json:"humanUnread,omitempty"`
	HumanNotifySeq       int64       `json:"humanNotifySeq,omitempty"`
	HumanNotifyKind      string      `json:"humanNotifyKind,omitempty"`
	HumanNotifySummary   string      `json:"humanNotifySummary,omitempty"`
	CreatedAt            int64       `json:"createdAt"`
	UpdatedAt            int64       `json:"updatedAt"`
	ArchivedAt           *int64      `json:"archivedAt,omitempty"`
}

// TokenUsage summarizes per-attempt token counts reported by ACP PromptResponse.Usage.
type TokenUsage struct {
	Input       int64 `json:"input,omitempty"`
	Output      int64 `json:"output,omitempty"`
	CachedRead  int64 `json:"cachedRead,omitempty"`
	CachedWrite int64 `json:"cachedWrite,omitempty"`
	Thought     int64 `json:"thought,omitempty"`
}

// TaskTokenUsageSummary aggregates token usage across a task's own attempts and its direct child sessions.
type TaskTokenUsageSummary struct {
	Self           *TokenUsage `json:"self,omitempty"`
	Children       *TokenUsage `json:"children,omitempty"`
	Total          *TokenUsage `json:"total,omitempty"`
	ChildCount     int         `json:"childCount,omitempty"`
	ColdResetCount int         `json:"coldResetCount,omitempty"`
}

// ContextUsage reports the latest live context window usage emitted by ACP acp.usage events
// for the task's current session.
type ContextUsage struct {
	Used      int64  `json:"used"`
	Size      int64  `json:"size"`
	AttemptID string `json:"attemptId,omitempty"`
	UpdatedAt int64  `json:"updatedAt"`
}

// Authoritative per-attempt turn presence modes persisted on attempts and projected to AttemptView.
const (
	TurnPresenceHumanPresent     = "human_present"
	TurnPresenceSubscribedWakeup = "subscribed_wakeup"
	TurnPresenceUnattended       = "unattended"
	TurnPresenceHebi8Human       = "hebi8_human"
	TurnPresenceHebi8Patrol      = "hebi8_patrol"
)

// AttemptView represents one execution attempt of a task.
type AttemptView struct {
	AttemptID            string                      `json:"attemptId"`
	TaskID               string                      `json:"taskId"`
	ProjectID            string                      `json:"projectId"`
	AttemptNo            int                         `json:"attemptNo"`
	MachineID            string                      `json:"machineId"`
	Adapter              Adapter                     `json:"adapter"`
	PartID               string                      `json:"partId,omitempty"`
	LocationID           string                      `json:"locationId,omitempty"`
	Isolation            LocationIsolation           `json:"isolation,omitempty"`
	TriggerKind          TriggerKind                 `json:"triggerKind"`
	InitiatorActorKind   ActorKind                   `json:"initiatorActorKind,omitempty"`
	TurnPresenceMode     string                      `json:"turnPresenceMode,omitempty"`
	VoiceMode            bool                        `json:"voiceMode,omitempty"`
	BusWakeReason        string                      `json:"busWakeReason,omitempty"`
	BusWakeTicketID      string                      `json:"busWakeTicketId,omitempty"`
	PromptText           string                      `json:"promptText,omitempty"`
	InputIDs             []string                    `json:"inputIds,omitempty"`
	Attachments          []PromptAttachment          `json:"attachments,omitempty"`
	MCPs                 []string                    `json:"mcps,omitempty"`
	RefTasks             []ReferencedTaskMeta        `json:"refTasks,omitempty"`
	ChildResult          *ChildResultMeta            `json:"childResult,omitempty"`
	ChildResults         []ChildResultMeta           `json:"childResults,omitempty"`
	DelegatedFromTaskID  string                      `json:"delegatedFromTaskId,omitempty"`
	DelegatedRelation    string                      `json:"delegatedRelation,omitempty"`
	WorktreePath         string                      `json:"worktreePath,omitempty"`
	BaseSHA              string                      `json:"baseSha,omitempty"`
	OutputDeliveryID     string                      `json:"outputDeliveryId,omitempty"`
	FolderChanges        *FolderChangesSummary       `json:"folderChanges,omitempty"`
	TokenUsage           *TokenUsage                 `json:"tokenUsage,omitempty"`
	SessionResetReason   SessionResetReason          `json:"sessionResetReason,omitempty"`
	ReplyKind            AttemptReplyKind            `json:"replyKind,omitempty"`
	State                AttemptState                `json:"state"`
	CompletionSource     *CompletionSource           `json:"completionSource,omitempty"`
	ErrorCode            string                      `json:"errorCode,omitempty"`
	ErrorDetail          string                      `json:"errorDetail,omitempty"`
	ExecutionDisposition AttemptExecutionDisposition `json:"executionDisposition,omitempty"`
	LateTerminalState    AttemptState                `json:"lateTerminalState,omitempty"`
	LateCompletedAt      int64                       `json:"lateCompletedAt,omitempty"`
	DispatchedAt         int64                       `json:"dispatchedAt,omitempty"`
	RunnerReceivedAt     int64                       `json:"runnerReceivedAt,omitempty"`
	LastRenewedAt        int64                       `json:"lastRenewedAt,omitempty"`
	PendingOutboxAt      int64                       `json:"pendingOutboxAt,omitempty"`
	ReconciledAt         int64                       `json:"reconciledAt,omitempty"`
	StartedAt            int64                       `json:"startedAt"`
	FinishedAt           *int64                      `json:"finishedAt,omitempty"`
}

// TaskSummary represents a logical task in list & timeline headers.
type TaskSummary struct {
	TaskID                string        `json:"taskId"`
	ProjectID             string        `json:"projectId"`
	ParentTaskID          string        `json:"parentTaskId,omitempty"`
	RootTaskID            string        `json:"rootTaskId,omitempty"`
	SettlePolicy          string        `json:"settlePolicy,omitempty"`
	BarrierGroup          string        `json:"barrierGroup,omitempty"`
	AfterTaskID           string        `json:"afterTaskId,omitempty"`
	DelegatedByAttemptID  string        `json:"delegatedByAttemptId,omitempty"`
	DelegatedRole         string        `json:"delegatedRole,omitempty"`
	ChildCount            int           `json:"childCount,omitempty"`
	ActiveChildCount      int           `json:"activeChildCount,omitempty"`
	PendingChildApprovals int           `json:"pendingChildApprovals,omitempty"`
	Title                 string        `json:"title"`
	Goal                  string        `json:"goal"`
	Tags                  []string      `json:"tags,omitempty"`
	RequiredCapability    string        `json:"requiredCapability"`
	PreferredAdapter      Adapter       `json:"preferredAdapter"`
	State                 TaskState     `json:"state"`
	WaitingReason         string        `json:"waitingReason,omitempty"`
	ActiveAttemptID       string        `json:"activeAttemptId,omitempty"`
	ActiveAttemptState    *AttemptState `json:"activeAttemptState,omitempty"`
	LatestDeliveryID      string        `json:"latestDeliveryId,omitempty"`
	LatestDeliveryHead    string        `json:"latestDeliveryHead,omitempty"`
	OpenAnnotationCount   int           `json:"openAnnotationCount"`
	DeliveryCount         int           `json:"deliveryCount"`
	QueuedInputCount      int           `json:"queuedInputCount"`
	WorkerCount           int           `json:"workerCount"`
	Version               int64         `json:"version"`
	ReadyVersion          int64         `json:"readyVersion"`
	SeenReadyVersion      int64         `json:"seenReadyVersion,omitempty"`
	SeenEventSeq          int64         `json:"seenEventSeq,omitempty"`
	SeenEventID           string        `json:"seenEventId,omitempty"`
	HumanSubscribed       bool          `json:"humanSubscribed,omitempty"`
	HumanUnread           bool          `json:"humanUnread,omitempty"`
	HumanNotifySeq        int64         `json:"humanNotifySeq,omitempty"`
	HumanNotifyKind       string        `json:"humanNotifyKind,omitempty"`
	HumanNotifySummary    string        `json:"humanNotifySummary,omitempty"`
	CreatedBy             TaskCreatedBy `json:"createdBy"`
	CreatedAt             int64         `json:"createdAt"`
	UpdatedAt             int64         `json:"updatedAt"`
	ArchivedAt            *int64        `json:"archivedAt,omitempty"`
}

// ListTasksResponse is returned by GET /api/tasks.
type ListTasksResponse struct {
	Tasks         []TaskSummary  `json:"tasks"`
	ProjectCounts map[string]int `json:"projectCounts,omitempty"`
	MachineCounts map[string]int `json:"machineCounts,omitempty"`
	TotalCount    int            `json:"totalCount,omitempty"`
}

// EventRecord is a single row from the unified append-only events log.
type EventRecord struct {
	Seq        int64           `json:"seq"`
	EventID    string          `json:"eventId"`
	StreamID   string          `json:"streamId"`
	ProjectID  string          `json:"projectId,omitempty"`
	TaskID     string          `json:"taskId,omitempty"`
	AttemptID  string          `json:"attemptId,omitempty"`
	ActorKind  ActorKind       `json:"actorKind"`
	ActorID    string          `json:"actorId"`
	Kind       EventKind       `json:"kind"`
	Visibility EventVisibility `json:"visibility"`
	Payload    map[string]any  `json:"payload"`
	CreatedAt  int64           `json:"createdAt"`
}

// TaskTimelineResponse powers the center workbench timeline pane.
type TaskTimelineResponse struct {
	ReplyEventIDs      map[string]string        `json:"replyEventIds,omitempty"`
	InTurnInputs       []InTurnInput            `json:"inTurnInputs,omitempty"`
	Task               TaskSummary              `json:"task"`
	RuntimeConfig      map[string]string        `json:"runtimeConfig,omitempty"`
	ContextUsage       *ContextUsage          `json:"contextUsage,omitempty"`
	TokenUsage         *TaskTokenUsageSummary `json:"tokenUsage,omitempty"`
	Commands           *[]AgentSlashCommand     `json:"commands,omitempty"`
	ParentSummary      *ParentTaskRef           `json:"parentSummary,omitempty"`
	Children           []ChildTaskView          `json:"children,omitempty"`
	SiblingChildren    []ChildTaskView          `json:"siblingChildren,omitempty"`
	Attempts           []AttemptView            `json:"attempts"`
	Deliveries         []DeliveryView           `json:"deliveries"`
	CodeReview         *TaskCodeReviewSummary   `json:"codeReview,omitempty"`
	Annotations        []AnnotationView         `json:"annotations"`
	PendingInputs      []PendingInput           `json:"pendingInputs"`
	Approvals          []ApprovalView           `json:"approvals"`
	Sources            []TaskSource             `json:"sources"`
	BoardMembers       []BoardMemberCursor      `json:"boardMembers"`
	Events             []EventRecord            `json:"events"`
	SnapshotSeq        int64                    `json:"snapshotSeq,omitempty"`
	RecentAttemptRaw   map[string][]EventRecord `json:"recentAttemptRaw,omitempty"`
	AttemptRawComplete map[string]bool          `json:"attemptRawComplete,omitempty"`
}

// DiffFileStat summarizes one changed file in a delivery diff.
type DiffFileStat struct {
	Path       string `json:"path"`
	OldPath    string `json:"oldPath,omitempty"`
	Status     string `json:"status"`
	Insertions int    `json:"insertions"`
	Deletions  int    `json:"deletions"`
	Binary     bool   `json:"binary"`
}

// DeliveryDetailResponse is returned by GET /api/deliveries/:deliveryId.
type DeliveryDetailResponse struct {
	Delivery      DeliveryView       `json:"delivery"`
	RyugiBindings []RyugiBindingView `json:"ryugiBindings"`
	Annotations   []AnnotationView   `json:"annotations"`
	DiffFiles     []DiffFileStat     `json:"diffFiles"`
	Project       ProjectView        `json:"project"`
}

// DeliveryDiffResponse is returned by GET /api/deliveries/:deliveryId/diff.
type DeliveryDiffResponse struct {
	DeliveryID string         `json:"deliveryId"`
	BaseSHA    string         `json:"baseSha"`
	HeadSHA    string         `json:"headSha"`
	File       string         `json:"file,omitempty"`
	Files      []DiffFileStat `json:"files"`
	DiffText   string         `json:"diffText"`
}

// ManualImportRequest is submitted by `orbit deliver` in Phase 0.
type ManualImportRequest struct {
	DeliveryID      string             `json:"deliveryId"`
	ProjectID       string             `json:"projectId"`
	TaskID          string             `json:"taskId,omitempty"`
	Title           string             `json:"title,omitempty"`
	Summary         string             `json:"summary"`
	SourceMachineID string             `json:"sourceMachineId,omitempty"`
	BaseSHA         string             `json:"baseSha"`
	HeadSHA         string             `json:"headSha"`
	GitRef          string             `json:"gitRef"`
	Kind            DeliveryKind       `json:"kind,omitempty"`
	Blobs           []BlobManifestItem `json:"blobs,omitempty"`
	RyugiArtifacts  []string           `json:"ryugiArtifacts,omitempty"`
	WorktreePath    string             `json:"worktreePath,omitempty"`
	IdempotencyKey  string             `json:"idempotencyKey,omitempty"`
}

// ManualImportResponse returns the created delivery and associated task/attempt/bindings.
type ManualImportResponse struct {
	Task          TaskSummary        `json:"task"`
	Attempt       AttemptView        `json:"attempt"`
	Delivery      DeliveryView       `json:"delivery"`
	RyugiBindings []RyugiBindingView `json:"ryugiBindings"`
	InboxItem     InboxItemView      `json:"inboxItem"`
	Created       bool               `json:"created"`
	RyugiError    string             `json:"ryugiError,omitempty"`
}

// TaskCodeReviewSummary summarizes live worktree (or fallback mirror) code changes for RightCard and Timeline.
type TaskCodeReviewSummary struct {
	Available          bool   `json:"available"`
	Source             string `json:"source,omitempty"`
	TotalBaseSHA       string `json:"totalBaseSha,omitempty"`
	StepBaseSHA        string `json:"stepBaseSha,omitempty"`
	HeadSHA            string `json:"headSha,omitempty"`
	Dirty              bool   `json:"dirty,omitempty"`
	HasPriorCheckpoint bool   `json:"hasPriorCheckpoint,omitempty"`
	IsCheckpointed     bool   `json:"isCheckpointed,omitempty"`
	CanUndoCheckpoint  bool   `json:"canUndoCheckpoint,omitempty"`
	StepFilesChanged   int    `json:"stepFilesChanged"`
	StepInsertions     int    `json:"stepInsertions"`
	StepDeletions      int    `json:"stepDeletions"`
	TotalFilesChanged  int    `json:"totalFilesChanged"`
	TotalInsertions    int    `json:"totalInsertions"`
	TotalDeletions     int    `json:"totalDeletions"`
}

// TaskCodeReviewResponse is returned by GET /api/tasks/:taskId/review.
type TaskCodeReviewResponse struct {
	TaskID      string                `json:"taskId"`
	Scope       string                `json:"scope"`
	BaseSHA     string                `json:"baseSha"`
	HeadSHA     string                `json:"headSha"`
	Dirty       bool                  `json:"dirty,omitempty"`
	Summary     TaskCodeReviewSummary `json:"summary"`
	DiffFiles   []DiffFileStat        `json:"diffFiles"`
	Annotations []AnnotationView      `json:"annotations"`
}

// TaskCodeDiffResponse is returned by GET /api/tasks/:taskId/review/diff.
type TaskCodeDiffResponse struct {
	TaskID   string         `json:"taskId"`
	Scope    string         `json:"scope"`
	BaseSHA  string         `json:"baseSha"`
	HeadSHA  string         `json:"headSha"`
	File     string         `json:"file,omitempty"`
	Files    []DiffFileStat `json:"files"`
	DiffText string         `json:"diffText"`
}

// TaskCheckpointResponse is returned by POST /api/tasks/:taskId/review/checkpoint and /uncheckpoint.
type TaskCheckpointResponse struct {
	TaskID            string                `json:"taskId"`
	CheckpointSHA     string                `json:"checkpointSha,omitempty"`
	IsCheckpointed    bool                  `json:"isCheckpointed"`
	CanUndoCheckpoint bool                  `json:"canUndoCheckpoint"`
	Summary           TaskCodeReviewSummary `json:"summary"`
}

// CreateAnnotationRequest creates a review annotation anchored on a delivery.
type CreateAnnotationRequest struct {
	ProjectID string           `json:"projectId,omitempty"`
	TaskID    string           `json:"taskId,omitempty"`
	Source    AnnotationSource `json:"source,omitempty"`
	Anchor    AnnotationAnchor `json:"anchor"`
	Body      string           `json:"body"`
}

// CreateAnnotationResponse returns the created (or idempotently matched) annotation.
type CreateAnnotationResponse struct {
	Annotation AnnotationView `json:"annotation"`
	Created    bool           `json:"created"`
}

// DeleteAnnotationResponse confirms deletion of an open review annotation.
type DeleteAnnotationResponse struct {
	AnnotationID string `json:"annotationId"`
	TaskID       string `json:"taskId"`
	DeliveryID   string `json:"deliveryId"`
	Deleted      bool   `json:"deleted"`
}

// GlobalArtifactView describes a reusable cross-session Artifact (Ryugi canvas or document blob).
type GlobalArtifactView struct {
	ArtifactID      string `json:"artifactId"`
	Kind            string `json:"kind"`
	Title           string `json:"title"`
	ProjectID       string `json:"projectId"`
	ProjectName     string `json:"projectName"`
	TaskID          string `json:"taskId"`
	TaskTitle       string `json:"taskTitle"`
	DeliveryID      string `json:"deliveryId"`
	Locator         string `json:"locator"`
	OpenURL         string `json:"openUrl,omitempty"`
	BlobSHA256      string `json:"blobSha256,omitempty"`
	SizeBytes       int64  `json:"sizeBytes,omitempty"`
	OpenAnnotations int    `json:"openAnnotations"`
	CreatedAt       int64  `json:"createdAt"`
	UpdatedAt       int64  `json:"updatedAt"`
}

// ListArtifactsResponse returns globally visible reusable Artifacts ordered by recency.
type ListArtifactsResponse struct {
	Artifacts []GlobalArtifactView `json:"artifacts"`
}

// RyugiSyncResponse summarizes a manual or scheduled Ryugi sync operation.
type RyugiSyncResponse struct {
	DeliveryID     string             `json:"deliveryId"`
	RyugiSyncState RyugiSyncState     `json:"ryugiSyncState"`
	BindingsSynced int                `json:"bindingsSynced"`
	NewAnnotations int                `json:"newAnnotations"`
	ReceiptsAcked  int                `json:"receiptsAcked"`
	RyugiBindings  []RyugiBindingView `json:"ryugiBindings"`
	Errors         []string           `json:"errors,omitempty"`
}

// ReloadConfigResponse reports counts after reloading YAML registries.
type ReloadConfigResponse struct {
	ProjectsLoaded int `json:"projectsLoaded"`
	MachinesLoaded int `json:"machinesLoaded"`
}

// GCPauseRequest toggles the Hub maintenance GC pause lock.
type GCPauseRequest struct {
	Paused     bool   `json:"paused"`
	Reason     string `json:"reason,omitempty"`
	TTLSeconds int    `json:"ttlSeconds,omitempty"`
}

// GCPauseResponse reports current maintenance GC pause lock state.
type GCPauseResponse struct {
	Paused    bool   `json:"paused"`
	Reason    string `json:"reason,omitempty"`
	ExpiresAt *int64 `json:"expiresAt,omitempty"`
}

// WSServerMessage is the wire frame sent over /ws/client.
type WSServerMessage struct {
	Type          WSMessageType              `json:"type"`
	Events        []EventRecord              `json:"events,omitempty"`
	Event         *EventRecord               `json:"event,omitempty"`
	AgentAuth     *AgentAuthSessionView      `json:"agentAuth,omitempty"`
	Updates       *FleetUpdateStatusResponse `json:"updates,omitempty"`
	ReplayHeadSeq int64                      `json:"replayHeadSeq,omitempty"`
	AttemptIDs    []string                   `json:"attemptIds,omitempty"`
	Seq           int64                      `json:"seq,omitempty"`
	ServerTime    int64                      `json:"serverTime,omitempty"`
}

// MarshalJSON ensures authoritative seq is always emitted (including 0 on a fresh workspace)
// for pong and replay_end frames while keeping seq omitted when zero on other frame types.
func (m WSServerMessage) MarshalJSON() ([]byte, error) {
	if m.Seq != 0 || (m.Type != WSMessagePong && m.Type != WSMessageReplayEnd) {
		type alias WSServerMessage
		return json.Marshal(alias(m))
	}
	type withSeq struct {
		Type          WSMessageType              `json:"type"`
		Events        []EventRecord              `json:"events,omitempty"`
		Event         *EventRecord               `json:"event,omitempty"`
		AgentAuth     *AgentAuthSessionView      `json:"agentAuth,omitempty"`
		Updates       *FleetUpdateStatusResponse `json:"updates,omitempty"`
		ReplayHeadSeq int64                      `json:"replayHeadSeq,omitempty"`
		AttemptIDs    []string                   `json:"attemptIds,omitempty"`
		Seq           int64                      `json:"seq"`
		ServerTime    int64                      `json:"serverTime,omitempty"`
	}
	return json.Marshal(withSeq(m))
}

// WSClientMessage is a control frame sent from a client to Hub over /ws/client.
type WSClientMessage struct {
	Type       WSClientMessageType `json:"type"`
	AttemptIDs []string            `json:"attemptIds,omitempty"`
}

// PendingInput represents a queued follow-up message or annotation batch waiting
// to be consumed by a task session (rendered as dashed bubbles at the tail of the chat stream).
type PendingInput struct {
	InputID             string             `json:"inputId"`
	TaskID              string             `json:"taskId"`
	ProjectID           string             `json:"projectId"`
	Kind                PendingInputKind   `json:"kind"`
	Source              PendingInputSource `json:"source"`
	Body                string             `json:"body"`
	Payload             map[string]any     `json:"payload"`
	Position            int                `json:"position"`
	State               PendingInputState  `json:"state"`
	CreatedAt           int64              `json:"createdAt"`
	UpdatedAt           int64              `json:"updatedAt"`
	DispatchedAttemptID string             `json:"dispatchedAttemptId,omitempty"`
}

// BoardMemberCursor tracks a native swarm or cross-machine worker on a task's board.
type BoardMemberCursor struct {
	TaskID            string           `json:"taskId"`
	ProjectID         string           `json:"projectId"`
	MemberName        string           `json:"memberName"`
	MachineID         string           `json:"machineId,omitempty"`
	Adapter           Adapter          `json:"adapter,omitempty"`
	State             BoardMemberState `json:"state"`
	LastConsumedSeq   int64            `json:"lastConsumedSeq"`
	CurrentStep       string           `json:"currentStep,omitempty"`
	WorkerTaskID      string           `json:"workerTaskId,omitempty"`
	SourceKind        string           `json:"sourceKind,omitempty"`
	Role              string           `json:"role,omitempty"`
	Brief             string           `json:"brief,omitempty"`
	ExternalSessionID string           `json:"externalSessionId,omitempty"`
	UpdatedAt         int64            `json:"updatedAt"`
}

// WorkerStreamResponse is returned by GET /api/tasks/:taskId/workers/:workerName/stream.
type WorkerStreamResponse struct {
	TaskID                 string             `json:"taskId"`
	WorkerName             string             `json:"workerName"`
	Member                 *BoardMemberCursor `json:"member,omitempty"`
	PrivateStreamAvailable bool               `json:"privateStreamAvailable"`
	StreamNotice           string             `json:"streamNotice,omitempty"`
	Events                 []EventRecord      `json:"events"`
}

// TaskSource is a file, link, or context anchor attached to a session's Sources card.
type TaskSource struct {
	SourceID  string         `json:"sourceId"`
	TaskID    string         `json:"taskId"`
	ProjectID string         `json:"projectId"`
	Kind      TaskSourceKind `json:"kind"`
	Label     string         `json:"label"`
	URIOrRef  string         `json:"uriOrRef"`
	CreatedAt int64          `json:"createdAt"`
}

// ApprovalOption describes one selectable choice on an approval request.
type ApprovalOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Kind  string `json:"kind"`
}

// ElicitationDecision carries a structured human response to an ACP elicitation/create request.
type ElicitationDecision struct {
	Action  ElicitationAction `json:"action"`
	Content map[string]any    `json:"content,omitempty"`
}

// ApprovalView represents an approval record in the strict delivery/crash-window state machine.
type ApprovalView struct {
	ApprovalID        string               `json:"approvalId"`
	ProjectID         string               `json:"projectId"`
	TaskID            string               `json:"taskId"`
	AttemptID         string               `json:"attemptId"`
	Kind              ApprovalKind         `json:"kind"`
	ActionName        string               `json:"actionName"`
	TargetEnv         string               `json:"targetEnv"`
	InputSHA          string               `json:"inputSha"`
	Payload           map[string]any       `json:"payload"`
	PayloadSHA256     string               `json:"payloadSha256"`
	ACPRPCID          string               `json:"acpRpcId,omitempty"`
	RunnerInstanceID  string               `json:"runnerInstanceId,omitempty"`
	Options           []ApprovalOption     `json:"options"`
	RequestedBy       ApprovalRequestedBy  `json:"requestedBy"`
	State             ApprovalState        `json:"state"`
	DeliveryAttempted bool                 `json:"deliveryAttempted,omitempty"`
	DecisionID        string               `json:"decisionId,omitempty"`
	SelectedOptionID  string               `json:"selectedOptionId,omitempty"`
	DecidedBy         *ApprovalDecidedBy   `json:"decidedBy,omitempty"`
	DecisionNote      string               `json:"decisionNote,omitempty"`
	Elicitation       *ElicitationDecision `json:"elicitation,omitempty"`
	ExpiresAt         int64                `json:"expiresAt"`
	CreatedAt         int64                `json:"createdAt"`
	DecidedAt         *int64               `json:"decidedAt,omitempty"`
	ConsumedAt        *int64               `json:"consumedAt,omitempty"`
}

// PAFocusPointer references a pinned project, task, or delivery tracked by the global PA.
type PAFocusPointer struct {
	Kind     string `json:"kind"`
	ID       string `json:"id"`
	Label    string `json:"label"`
	PinnedAt int64  `json:"pinnedAt"`
}

// PAStateView exposes the global PA's attention pointers and event watermark (zero fact copies).
type PAStateView struct {
	PAID              string           `json:"paId"`
	ActivePAThreadID  string           `json:"activePaThreadId,omitempty"`
	ActiveWBSessionID string           `json:"activeWbSessionId,omitempty"`
	LastReadEventSeq  int64            `json:"lastReadEventSeq"`
	FocusPointers     []PAFocusPointer `json:"focusPointers"`
	UpdatedAt         int64            `json:"updatedAt"`
}

// PAThread represents one conversation thread in PA Space.
type PAThread struct {
	PAThreadID  string         `json:"paThreadId"`
	Title       string         `json:"title"`
	WBSessionID string         `json:"wbSessionId,omitempty"`
	Status      PAThreadStatus `json:"status"`
	CreatedAt   int64          `json:"createdAt"`
	UpdatedAt   int64          `json:"updatedAt"`
}

// PAActionResult summarizes one audited action executed during a PA turn.
type PAActionResult struct {
	Action  string         `json:"action"`
	Status  string         `json:"status"`
	Summary string         `json:"summary"`
	Data    map[string]any `json:"data,omitempty"`
}

// PAMessage is one message row inside a PAThread.
type PAMessage struct {
	MessageID    string           `json:"messageId"`
	PAThreadID   string           `json:"paThreadId"`
	Role         PAMessageRole    `json:"role"`
	Content      string           `json:"content"`
	DeltaFromSeq int64            `json:"deltaFromSeq,omitempty"`
	DeltaToSeq   int64            `json:"deltaToSeq,omitempty"`
	Actions      []PAActionResult `json:"actions,omitempty"`
	CreatedAt    int64            `json:"createdAt"`
}

// PABriefRequest filters a stateless Brief Me summary.
type PABriefRequest struct {
	SinceHours int    `json:"sinceHours,omitempty"`
	ProjectID  string `json:"projectId,omitempty"`
}

// PABriefResponse is returned by POST /api/pa/brief (<1s stateless event/inbox/task aggregation).
type PABriefResponse struct {
	GeneratedAt              int64           `json:"generatedAt"`
	SnapshotSeq              int64           `json:"snapshotSeq"`
	SinceHours               int             `json:"sinceHours"`
	ProjectID                string          `json:"projectId,omitempty"`
	Summary                  string          `json:"summary"`
	OpenInboxCount           int             `json:"openInboxCount"`
	TotalActiveTaskCount     int             `json:"totalActiveTaskCount,omitempty"`
	TotalBlockedTaskCount    int             `json:"totalBlockedTaskCount,omitempty"`
	TotalRecentDeliveryCount int             `json:"totalRecentDeliveryCount,omitempty"`
	OpenInboxItems           []InboxItemView `json:"openInboxItems"`
	ActiveTasks              []TaskSummary   `json:"activeTasks"`
	BlockedTasks             []TaskSummary   `json:"blockedTasks"`
	RecentDeliveries         []DeliveryView  `json:"recentDeliveries"`
	Machines                 []MachineView   `json:"machines"`
	RecentEvents             []EventRecord   `json:"recentEvents"`
}

// WSTicketResponse returns a short-lived single-use ticket for browser /ws/client handshakes.
type WSTicketResponse struct {
	Ticket    string `json:"ticket"`
	ExpiresAt int64  `json:"expiresAt"`
}

// CreateTaskSourceInput specifies a source to attach during task creation or POST /sources.
type CreateTaskSourceInput struct {
	Kind     TaskSourceKind `json:"kind"`
	Label    string         `json:"label"`
	URIOrRef string         `json:"uriOrRef"`
}

// ReviewArbiterSpec configures the optional 1-shot 3rd-party heterogeneous Arbiter
// invoked before escalating a Worker <-> Reviewer disagreement to the parent session.
type ReviewArbiterSpec struct {
	Disabled bool    `json:"disabled,omitempty"`
	Adapter  Adapter `json:"adapter,omitempty"`
	Model    string  `json:"model,omitempty"`
	Effort   string  `json:"effort,omitempty"`
}

// ReviewGateSpec configures a Hub-managed Worker <-> Reviewer bounded revision loop (max depth = 1).
type ReviewGateSpec struct {
	Adapter         Adapter            `json:"adapter,omitempty"`
	Model           string             `json:"model,omitempty"`
	Effort          string             `json:"effort,omitempty"`
	Rubric          string             `json:"rubric,omitempty"`
	MaxRounds       int                `json:"maxRounds,omitempty"`
	AllowedFiles    []string           `json:"allowedFiles,omitempty"`
	ClosedDecisions []string           `json:"closedDecisions,omitempty"`
	Arbiter         *ReviewArbiterSpec `json:"arbiter,omitempty"`
}

// CreateTaskRequest creates a new task under a real project or virtual _scratch/_pa project.
type CreateTaskRequest struct {
	Title                  string                  `json:"title,omitempty"`
	Goal                   string                  `json:"goal"`
	Tags                   []string                `json:"tags,omitempty"`
	ParentTaskID           string                  `json:"parentTaskId,omitempty"`
	DelegatedByTaskID      string                  `json:"delegatedByTaskId,omitempty"`
	NotifyUpstream         bool                    `json:"notifyUpstream,omitempty"`
	SettlePolicy           string                  `json:"settlePolicy,omitempty"`
	BarrierGroup           string                  `json:"barrierGroup,omitempty"`
	AfterTaskID            string                  `json:"afterTaskId,omitempty"`
	InputDeliveryID        string                  `json:"inputDeliveryId,omitempty"`
	ReviewGate             *ReviewGateSpec         `json:"reviewGate,omitempty"`
	DelegatedByAttemptID   string                  `json:"delegatedByAttemptId,omitempty"`
	DelegatedRole          string                  `json:"delegatedRole,omitempty"`
	NotifyParent           *bool                   `json:"notifyParent,omitempty"`
	MachineID              string                  `json:"machineId,omitempty"`
	PartID                 string                  `json:"partId,omitempty"`
	LocationID             string                  `json:"locationId,omitempty"`
	UseWorktree            *bool                   `json:"useWorktree,omitempty"`
	Attachments            []PromptAttachment      `json:"attachments,omitempty"`
	ReferencedTaskIDs      []string                `json:"referencedTaskIds,omitempty"`
	RequiredCapability     string                  `json:"requiredCapability,omitempty"`
	RequiredResources      []string                `json:"requiredResources,omitempty"`
	Adapter                Adapter                 `json:"adapter,omitempty"`
	Config                 map[string]string       `json:"config,omitempty"`
	ExplicitFullPermission bool                    `json:"explicitFullPermission,omitempty"`
	ImportDirtyWorkspace   bool                    `json:"importDirtyWorkspace,omitempty"`
	Sources                []CreateTaskSourceInput `json:"sources,omitempty"`
	IdempotencyKey         string                  `json:"idempotencyKey,omitempty"`
	SwarmIdleTimeoutMs     int64                   `json:"swarmIdleTimeoutMs,omitempty"`
	VoiceMode              bool                    `json:"voiceMode,omitempty"`
}

// CreateChildTaskRequest spawns a delegated child task under a parent session.
type CreateChildTaskRequest struct {
	Title                  string            `json:"title,omitempty"`
	Role                   string            `json:"role,omitempty"`
	Goal                   string            `json:"goal"`
	Tags                   []string          `json:"tags,omitempty"`
	ProjectID              string            `json:"projectId,omitempty"`
	MachineID              string            `json:"machineId,omitempty"`
	PartID                 string            `json:"partId,omitempty"`
	LocationID             string            `json:"locationId,omitempty"`
	UseWorktree            *bool             `json:"useWorktree,omitempty"`
	RequiredCapability     string            `json:"requiredCapability,omitempty"`
	Adapter                Adapter           `json:"adapter,omitempty"`
	Config                 map[string]string `json:"config,omitempty"`
	ExplicitFullPermission bool              `json:"explicitFullPermission,omitempty"`
	DelegatedByAttemptID   string            `json:"delegatedByAttemptId,omitempty"`
	NotifyParent           *bool             `json:"notifyParent,omitempty"`
	SettlePolicy           string            `json:"settlePolicy,omitempty"`
	BarrierGroup           string            `json:"barrierGroup,omitempty"`
	AfterTaskID            string            `json:"afterTaskId,omitempty"`
	ReviewGate             *ReviewGateSpec   `json:"reviewGate,omitempty"`
	IdempotencyKey         string            `json:"idempotencyKey,omitempty"`
}

// ListChildrenResponse returns the child sessions belonging to a parent task.
type ListChildrenResponse struct {
	ParentTaskID string          `json:"parentTaskId"`
	Children     []ChildTaskView `json:"children"`
}

// TaskTranscriptTurn summarizes one attempt turn in a compact, parent-consumable format.
type TaskTranscriptTurn struct {
	AttemptID    string       `json:"attemptId"`
	AttemptNo    int          `json:"attemptNo"`
	TriggerKind  TriggerKind  `json:"triggerKind"`
	State        AttemptState `json:"state"`
	Prompt       string       `json:"prompt,omitempty"`
	Reply        string       `json:"reply,omitempty"`
	ToolCount    int          `json:"toolCount"`
	ErrorDetail  string       `json:"errorDetail,omitempty"`
	DeliveryID   string       `json:"deliveryId,omitempty"`
	FilesChanged int          `json:"filesChanged,omitempty"`
	StartedAt    int64        `json:"startedAt"`
	FinishedAt   *int64       `json:"finishedAt,omitempty"`
}

// TaskTranscriptResponse returns compact per-attempt turns for reading a child or task session.
type TaskTranscriptResponse struct {
	TaskID            string               `json:"taskId"`
	ParentTaskID      string               `json:"parentTaskId,omitempty"`
	ProjectID         string               `json:"projectId"`
	Title             string               `json:"title"`
	State             TaskState            `json:"state"`
	OpenApprovalCount int                  `json:"openApprovalCount"`
	Turns             []TaskTranscriptTurn `json:"turns"`
}

// CreateTaskResponse returns the newly created (or idempotently matched) task and initial attempt.
type CreateTaskResponse struct {
	Task       TaskSummary  `json:"task"`
	Attempt    *AttemptView `json:"attempt,omitempty"`
	Sources    []TaskSource `json:"sources,omitempty"`
	Created    bool         `json:"created"`
	Dispatched bool         `json:"dispatched"`
}

// BindScratchTaskRequest migrates a _scratch free chat task to a real logical project.
type BindScratchTaskRequest struct {
	ProjectID string `json:"projectId"`
}

// BindScratchTaskResponse returns the rebound task summary.
type BindScratchTaskResponse struct {
	Task          TaskSummary `json:"task"`
	FromProjectID string      `json:"fromProjectId"`
	ToProjectID   string      `json:"toProjectId"`
}

// FollowupTaskRequest appends an instruction or switches capability/session for a task.
type FollowupTaskRequest struct {
	Message                string              `json:"message"`
	Mode                   FollowupMode        `json:"mode,omitempty"`
	DeferToNextTurn        bool                `json:"deferToNextTurn,omitempty"`
	MachineID              string              `json:"machineId,omitempty"`
	Attachments            []PromptAttachment  `json:"attachments,omitempty"`
	ReferencedTaskIDs      []string            `json:"referencedTaskIds,omitempty"`
	RequiredCapability     string              `json:"requiredCapability,omitempty"`
	RequiredResources      []string            `json:"requiredResources,omitempty"`
	Adapter                Adapter             `json:"adapter,omitempty"`
	Config                 map[string]string   `json:"config,omitempty"`
	ExplicitFullPermission bool                `json:"explicitFullPermission,omitempty"`
	VerifiedSite           bool                `json:"verifiedSite,omitempty"`
	VerifiedAttemptID      string              `json:"verifiedAttemptId,omitempty"`
	VoiceMode              bool                `json:"voiceMode,omitempty"`
	VoiceInterrupt         *VoiceInterruptNote `json:"voiceInterrupt,omitempty"`
	VoiceStream            *VoiceStreamNote    `json:"voiceStream,omitempty"`
}

// FollowupTaskResponse reports whether the follow-up was queued, steered, dispatched, or forked.
type FollowupTaskResponse struct {
	Mode           FollowupMode         `json:"mode"`
	Task           TaskSummary          `json:"task"`
	Attempt        *AttemptView         `json:"attempt,omitempty"`
	PendingInput   *PendingInput `json:"pendingInput,omitempty"`
	PendingInputID string        `json:"pendingInputId,omitempty"`
	ForkedTaskID   string        `json:"forkedTaskId,omitempty"`
	Dispatched     bool                 `json:"dispatched"`
}

// UpdateTaskMCPsRequest replaces a task's attached external MCP server names.
type UpdateTaskMCPsRequest struct {
	MCPs []string `json:"mcps"`
}

// UpdateTaskMCPsResponse returns the updated task summary and runtime config after updating MCP attachments.
type UpdateTaskMCPsResponse struct {
	Task          TaskSummary       `json:"task"`
	RuntimeConfig map[string]string `json:"runtimeConfig,omitempty"`
}

// RetryTaskRequest retries a failed/expired/waiting_resource/needs_verification task.
type RetryTaskRequest struct {
	VerifiedSite      bool   `json:"verifiedSite,omitempty"`
	VerifiedAttemptID string `json:"verifiedAttemptId,omitempty"`
	Note              string `json:"note,omitempty"`
}

// RetryTaskResponse returns the newly created retry attempt.
type RetryTaskResponse struct {
	Task       TaskSummary `json:"task"`
	Attempt    AttemptView `json:"attempt"`
	Dispatched bool        `json:"dispatched"`
}

// CancelTaskRequest cancels an active attempt on a task.
type CancelTaskRequest struct {
	Reason string `json:"reason,omitempty"`
}

// CancelTaskResponse reports the cancellation dispatch state.
type CancelTaskResponse struct {
	TaskID         string `json:"taskId"`
	AttemptID      string `json:"attemptId,omitempty"`
	CancelSent     bool   `json:"cancelSent"`
	ImmediateState string `json:"immediateState,omitempty"`
}

// AttemptRawEventsResponse returns lazy-loaded raw_acp events for one attempt.
type AttemptRawEventsResponse struct {
	AttemptID string        `json:"attemptId"`
	Events    []EventRecord `json:"events"`
}

// CreatePendingInputRequest adds a queued input item directly to a task's queue.
type CreatePendingInputRequest struct {
	Kind    PendingInputKind   `json:"kind,omitempty"`
	Source  PendingInputSource `json:"source,omitempty"`
	Body    string             `json:"body"`
	Payload map[string]any     `json:"payload,omitempty"`
}

// UpdatePendingInputRequest edits the body/payload of a queued pending input.
type UpdatePendingInputRequest struct {
	Body    string         `json:"body"`
	Payload map[string]any `json:"payload,omitempty"`
}

// ReorderPendingInputsRequest specifies the desired ordering of queued input IDs.
type ReorderPendingInputsRequest struct {
	InputIDs []string `json:"inputIds"`
}

// DispatchAnnotationsRequest atomically moves open annotations to queued and runs or queues them.
type DispatchAnnotationsRequest struct {
	AnnotationIDs     []string     `json:"annotationIds"`
	Mode              FollowupMode `json:"mode,omitempty"`
	Message           string       `json:"message,omitempty"`
	VerifiedSite      bool         `json:"verifiedSite,omitempty"`
	VerifiedAttemptID string       `json:"verifiedAttemptId,omitempty"`
}

// DispatchAnnotationsResponse reports the resulting attempt or queued pending input.
type DispatchAnnotationsResponse struct {
	TaskID       string        `json:"taskId"`
	QueuedCount  int           `json:"queuedCount"`
	Attempt      *AttemptView  `json:"attempt,omitempty"`
	PendingInput *PendingInput `json:"pendingInput,omitempty"`
	ForkedTaskID string        `json:"forkedTaskId,omitempty"`
	Dispatched   bool          `json:"dispatched"`
}

// DecideApprovalRequest submits a human decision against a pending approval.
type DecideApprovalRequest struct {
	OptionID              string               `json:"optionId"`
	ExpectedAttemptID     string               `json:"expectedAttemptId"`
	ExpectedPayloadSHA256 string               `json:"expectedPayloadSha256"`
	Note                  string               `json:"note,omitempty"`
	Elicitation           *ElicitationDecision `json:"elicitation,omitempty"`
}

// DecideApprovalResponse returns the updated approval and whether delivery to runner started.
type DecideApprovalResponse struct {
	Approval     ApprovalView `json:"approval"`
	SentToRunner bool         `json:"sentToRunner"`
}

// CreatePAThreadRequest starts a new PA conversation thread.
type CreatePAThreadRequest struct {
	Title string `json:"title,omitempty"`
}

// PAThreadDetailResponse returns one PA thread, its messages, and current PAState.
type PAThreadDetailResponse struct {
	Thread   PAThread    `json:"thread"`
	Messages []PAMessage `json:"messages"`
	PAState  PAStateView `json:"paState"`
}

// PAChatActionRequest optionally requests a structured deterministic PA control action.
type PAChatActionRequest struct {
	Action             string            `json:"action"` // brief | create_task | send_task_followup | cancel_task | list_projects_and_machines | read_task_timeline
	ProjectID          string            `json:"projectId,omitempty"`
	TaskID             string            `json:"taskId,omitempty"`
	Goal               string            `json:"goal,omitempty"`
	Message            string            `json:"message,omitempty"`
	Mode               FollowupMode      `json:"mode,omitempty"`
	RequiredCapability string            `json:"requiredCapability,omitempty"`
	Adapter            Adapter           `json:"adapter,omitempty"`
	Config             map[string]string `json:"config,omitempty"`
	IdempotencyKey     string            `json:"idempotencyKey,omitempty"`
}

// PAChatRequest sends one user turn to the global PA.
type PAChatRequest struct {
	ThreadID string               `json:"threadId,omitempty"`
	Message  string               `json:"message"`
	Action   *PAChatActionRequest `json:"action,omitempty"`
}

// PAChatResponse returns the PA turn response, updated event watermark, and any executed actions.
type PAChatResponse struct {
	Thread           PAThread         `json:"thread"`
	UserMessage      PAMessage        `json:"userMessage"`
	AssistantMessage PAMessage        `json:"assistantMessage"`
	DeltaFromSeq     int64            `json:"deltaFromSeq"`
	DeltaToSeq       int64            `json:"deltaToSeq"`
	DeltaEventCount  int              `json:"deltaEventCount"`
	FoldedRange      string           `json:"foldedRange,omitempty"`
	Actions          []PAActionResult `json:"actions,omitempty"`
	PAState          PAStateView      `json:"paState"`
}

// CreatePairingCodeRequest creates a short-lived one-time pairing code for joining a machine/client.
type CreatePairingCodeRequest struct {
	Scope         PairingScope `json:"scope,omitempty"`
	Role          MachineRole  `json:"role,omitempty"`
	BindMachineID string       `json:"bindMachineId,omitempty"`
	TTLSeconds    int          `json:"ttlSec,omitempty"`
}

// CreatePairingCodeResponse returns the newly minted pairing code (plain code shown once).
type CreatePairingCodeResponse struct {
	ID            string       `json:"id"`
	Code          string       `json:"code"`
	Scope         PairingScope `json:"scope"`
	Role          MachineRole  `json:"role,omitempty"`
	DiscoveryID   string       `json:"discoveryId,omitempty"`
	Fingerprint   string       `json:"fingerprint,omitempty"`
	BindMachineID string       `json:"bindMachineId,omitempty"`
	ExpiresAt     int64        `json:"expiresAt"`
	JoinCommand   string       `json:"joinCommand"`
	JoinLink      string       `json:"joinLink"`
	LoopbackOnly  bool         `json:"loopbackOnly,omitempty"`
}

// PairingCodeStatusResponse reports live pairing code status for polling / WS confirmation.
type PairingCodeStatusResponse struct {
	ID            string           `json:"id"`
	Scope         PairingScope     `json:"scope"`
	Role          MachineRole      `json:"role,omitempty"`
	Fingerprint   string           `json:"fingerprint,omitempty"`
	BindMachineID string           `json:"bindMachineId,omitempty"`
	State         PairingCodeState `json:"state"`
	MachineID     string           `json:"machineId,omitempty"`
	Online        bool             `json:"online"`
	ExpiresAt     int64            `json:"expiresAt"`
	ClaimedAt     *int64           `json:"claimedAt,omitempty"`
}

// ClaimMachineInfo carries self-reported metadata from the joining machine.
type ClaimMachineInfo struct {
	ProposedID    string    `json:"proposedId,omitempty"`
	DisplayName   string    `json:"displayName,omitempty"`
	OS            string    `json:"os,omitempty"`
	Arch          string    `json:"arch,omitempty"`
	Hostname      string    `json:"hostname,omitempty"`
	RunnerVersion string    `json:"runnerVersion,omitempty"`
	Capabilities  []string  `json:"capabilities,omitempty"`
	Adapters      []Adapter `json:"adapters,omitempty"`
}

// ClaimPairingRequest redeems a one-time pairing code for durable runner/client credentials.
type ClaimPairingRequest struct {
	Code       string            `json:"code"`
	WantRunner bool              `json:"wantRunner"`
	WantClient bool              `json:"wantClient"`
	Machine    *ClaimMachineInfo `json:"machine,omitempty"`
}

// ClaimPairingResponse delivers newly minted credentials to the joining node.
type ClaimPairingResponse struct {
	MachineID     string `json:"machineId,omitempty"`
	DisplayName   string `json:"displayName,omitempty"`
	WorkspaceName string `json:"workspaceName,omitempty"`
	HubOrigin     string `json:"hubOrigin"`
	WSURL         string `json:"wsUrl"`
	RunnerToken   string `json:"runnerToken,omitempty"`
	ClientToken   string `json:"clientToken,omitempty"`
}

// AuthHandoffResponse returns a 30-second single-use fragment handoff code for browser/desktop login.
type AuthHandoffResponse struct {
	Code      string `json:"code"`
	ExpiresAt int64  `json:"expiresAt"`
}

// ClaimAuthHandoffRequest exchanges a short-lived handoff code for a browser client token.
type ClaimAuthHandoffRequest struct {
	Code string `json:"code"`
}

// ClaimAuthHandoffResponse returns the minted browser client token and optional local machineId.
type ClaimAuthHandoffResponse struct {
	ClientToken string `json:"clientToken"`
	MachineID   string `json:"machineId,omitempty"`
}

// PairClientRequest redeems a one-time pairing code from a browser/client into a persistent client-only login session.
type PairClientRequest struct {
	Code       string `json:"code"`
	DeviceName string `json:"deviceName,omitempty"`
}

// PairClientResponse returns a persistent client-only bearer token (ock_) for a logged-in client device.
type PairClientResponse struct {
	ClientToken   string `json:"clientToken"`
	TokenID       string `json:"tokenId"`
	DeviceName    string `json:"deviceName"`
	WorkspaceName string `json:"workspaceName,omitempty"`
}

// ClientDeviceView represents one logged-in client device session (not an execution host/runner).
type ClientDeviceView struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Scope      string `json:"scope"`
	MachineID  string `json:"machineId,omitempty"`
	CreatedAt  int64  `json:"createdAt"`
	LastUsedAt *int64 `json:"lastUsedAt,omitempty"`
	IsCurrent  bool   `json:"isCurrent,omitempty"`
}

// ListClientsResponse lists all active logged-in client device sessions.
type ListClientsResponse struct {
	Clients []ClientDeviceView `json:"clients"`
}

// RevokeClientResponse confirms revocation of a client device token.
type RevokeClientResponse struct {
	ClientID string `json:"clientId"`
	Revoked  bool   `json:"revoked"`
}

// LogoutClientResponse confirms logout of the caller's current client session.
type LogoutClientResponse struct {
	LoggedOut bool `json:"loggedOut"`
}

// ListMachinesResponse returns the full merged machine & agent status list.
type ListMachinesResponse struct {
	Machines []MachineView `json:"machines"`
}

// UpdateMachineRequest updates mutable metadata (display alias, role, allowed roots, ssh alias) on a machine.
type UpdateMachineRequest struct {
	DisplayAlias *string      `json:"displayAlias,omitempty"`
	Role         *MachineRole `json:"role,omitempty"`
	AllowedRoots []string     `json:"allowedRoots,omitempty"`
	SSHAlias     *string      `json:"sshAlias,omitempty"`
}

// UpdateMachineAgentRequest patches dynamic per-machine agent overrides stored in SQLite.
type UpdateMachineAgentRequest struct {
	Enabled        *bool             `json:"enabled,omitempty"`
	Bin            *string           `json:"bin,omitempty"`
	MainCLIBin     *string           `json:"mainCliBin,omitempty"`
	Args           []string          `json:"args,omitempty"`
	DefaultModel   *string           `json:"defaultModel,omitempty"`
	DefaultEffort  *string           `json:"defaultEffort,omitempty"`
	SystemPrompt   *string           `json:"systemPrompt,omitempty"`
	MaxLiveWorkers *int              `json:"maxLiveWorkers,omitempty"`
	SetEnv         map[string]string `json:"setEnv,omitempty"`
	UnsetEnv       []string          `json:"unsetEnv,omitempty"`
	CopyEnvFrom    string            `json:"copyEnvFrom,omitempty"`
	CopyEnvKeys    []string          `json:"copyEnvKeys,omitempty"`
}

// InstallMachineAgentRequest optionally requests upgrading managed agent packages in-place.
type InstallMachineAgentRequest struct {
	Upgrade bool `json:"upgrade,omitempty"`
}

// TestMachineAgentRequest configures an optional live 1-token inference probe on agent testing.
type TestMachineAgentRequest struct {
	LivePrompt bool   `json:"livePrompt,omitempty"`
	Model      string `json:"model,omitempty"`
}

// MachineAgentActionResponse returns updated agent probe(s) after probe/test/install/update.
type MachineAgentActionResponse struct {
	MachineID   string               `json:"machineId"`
	Adapter     Adapter              `json:"adapter,omitempty"`
	Probe       *AgentProbe          `json:"probe,omitempty"`
	Agents      []AgentProbe         `json:"agents"`
	AgentQuotas []AgentQuotaSnapshot `json:"agentQuotas,omitempty"`
}

// RefreshMachineQuotasRequest optionally scopes a quota refresh to a single session adapter and/or force flag.
type RefreshMachineQuotasRequest struct {
	Adapter SessionAdapter `json:"adapter,omitempty"`
	Force   *bool          `json:"force,omitempty"`
}

// MachineQuotasResponse is returned by POST /api/machines/{machineId}/quotas/refresh.
type MachineQuotasResponse struct {
	MachineID   string               `json:"machineId"`
	AgentQuotas []AgentQuotaSnapshot `json:"agentQuotas"`
}

// DirEntryView describes one child directory returned by safe machine directory browsing.
type DirEntryView struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	IsGitRepo bool   `json:"isGitRepo"`
	Branch    string `json:"branch,omitempty"`
}

// ListDirsResponse returns safe directory listing for adding a project on a target machine.
type ListDirsResponse struct {
	MachineID  string         `json:"machineId"`
	Path       string         `json:"path"`
	ParentPath string         `json:"parentPath,omitempty"`
	HomePath   string         `json:"homePath"`
	Entries    []DirEntryView `json:"entries"`
}

// CheckRepoResponse validates a directory on a machine (Git repository or plain folder).
type CheckRepoResponse struct {
	Valid         bool   `json:"valid"`
	Exists        bool   `json:"exists,omitempty"`
	IsGit         bool   `json:"isGit,omitempty"`
	RepoRoot      string `json:"repoRoot,omitempty"`
	DefaultBranch string `json:"defaultBranch,omitempty"`
	RepoIdentity  string `json:"repoIdentity,omitempty"`
	RootCommit    string `json:"rootCommit,omitempty"`
	HeadSHA       string `json:"headSha,omitempty"`
	Dirty         bool   `json:"dirty,omitempty"`
	Ahead         int    `json:"ahead,omitempty"`
	Behind        int    `json:"behind,omitempty"`
	DisplayName   string `json:"displayName,omitempty"`
	Error         string `json:"error,omitempty"`
}

// CreateProjectRequest registers a local Git repository or plain folder dynamically via Hub API.
type CreateProjectRequest struct {
	MachineID      string  `json:"machineId"`
	RepoPath       string  `json:"repoPath"`
	DisplayName    string  `json:"displayName,omitempty"`
	ProjectID      string  `json:"projectId,omitempty"`
	DefaultAdapter Adapter `json:"defaultAdapter,omitempty"`
	AllowFolder    bool    `json:"allowFolder,omitempty"`
}

// CreateProjectResponse returns the newly registered project view.
type CreateProjectResponse struct {
	Project ProjectView `json:"project"`
}

// UpdateProjectSettingsRequest updates project name, default adapter, shared ENV, and system prompt.
type UpdateProjectSettingsRequest struct {
	DisplayName    *string         `json:"displayName,omitempty"`
	DefaultAdapter *Adapter        `json:"defaultAdapter,omitempty"`
	SystemPrompt   *string         `json:"systemPrompt,omitempty"`
	SharedEnv      []ProjectEnvVar `json:"sharedEnv,omitempty"`
}

// CreateProjectPartRequest adds a new logical component (Git repo or folder) to a project.
type CreateProjectPartRequest struct {
	Name      string          `json:"name"`
	Kind      ProjectPartKind `json:"kind,omitempty"`
	MachineID string          `json:"machineId,omitempty"`
	AbsPath   string          `json:"absPath,omitempty"`
}

// UpdateProjectPartRequest updates mutable metadata on a logical project part.
type UpdateProjectPartRequest struct {
	Name      *string          `json:"name,omitempty"`
	Kind      *ProjectPartKind `json:"kind,omitempty"`
	SortOrder *int             `json:"sortOrder,omitempty"`
}

// CreateProjectLocationRequest binds an explicit directory on a device to a project part.
type CreateProjectLocationRequest struct {
	MachineID string            `json:"machineId"`
	AbsPath   string            `json:"absPath"`
	IsDefault bool              `json:"isDefault,omitempty"`
	Isolation LocationIsolation `json:"isolation,omitempty"`
}

// UpdateProjectLocationRequest updates machine/path binding, default flag, or isolation mode for a location.
type UpdateProjectLocationRequest struct {
	MachineID *string            `json:"machineId,omitempty"`
	AbsPath   *string            `json:"absPath,omitempty"`
	IsDefault *bool              `json:"isDefault,omitempty"`
	Isolation *LocationIsolation `json:"isolation,omitempty"`
}

// DismissSuggestionRequest permanently ignores one shallow Git recommendation for a part.
type DismissSuggestionRequest struct {
	MachineID string `json:"machineId"`
	AbsPath   string `json:"absPath"`
}

// ProjectSuggestionsResponse returns optional shallow Git recommendations for a project.
type ProjectSuggestionsResponse struct {
	ProjectID   string                  `json:"projectId"`
	Suggestions []ProjectSuggestionView `json:"suggestions"`
}

// PromoteFolderChangesResponse returns the artifact delivery created from plain-folder changes.
type PromoteFolderChangesResponse struct {
	TaskID   string       `json:"taskId"`
	Delivery DeliveryView `json:"delivery"`
	Promoted bool         `json:"promoted"`
}

// NetworkSettingsView exposes current workspace name, duty priority, discovery ID, and external gateway status.
type NetworkSettingsView struct {
	WorkspaceName          string       `json:"workspaceName"`
	DiscoveryID            string       `json:"discoveryId,omitempty"`
	DutyPriority           []string     `json:"dutyPriority,omitempty"`
	ActiveDutyMachineID    string       `json:"activeDutyMachineId,omitempty"`
	PreferredIDE           IDEScheme    `json:"preferredIde,omitempty"`
	ExternalGatewayEnabled bool         `json:"externalGatewayEnabled"`
	ExternalGatewayCount   int          `json:"externalGatewayCount"`
	HubOrigin              string       `json:"hubOrigin"`
	ExtraOrigins           []string     `json:"extraOrigins,omitempty"`
	ExtraLogins            []string     `json:"extraLogins,omitempty"`
	TailscaleAvailable     bool         `json:"tailscaleAvailable"`
	TailscaleShared        bool         `json:"tailscaleShared"`
	TailscaleOrigin        string       `json:"tailscaleOrigin,omitempty"`
	TailscalePortConflict  bool         `json:"tailscalePortConflict,omitempty"`
	TailscaleHint          string       `json:"tailscaleHint,omitempty"`
	HubHost                *HubHostView `json:"hubHost,omitempty"`
}

// UpdateNetworkSettingsRequest updates workspace display name, controller priority, and gateway toggle.
type UpdateNetworkSettingsRequest struct {
	WorkspaceName          *string    `json:"workspaceName,omitempty"`
	DutyPriority           []string   `json:"dutyPriority,omitempty"`
	ExternalGatewayEnabled *bool      `json:"externalGatewayEnabled,omitempty"`
	HubDisplayAlias        *string    `json:"hubDisplayAlias,omitempty"`
	PreferredIDE           *IDEScheme `json:"preferredIde,omitempty"`
}

// TailscaleEnableRequest requests enabling Tailscale Serve multi-machine sharing.
type TailscaleEnableRequest struct {
	Port    int  `json:"port,omitempty"`
	Confirm bool `json:"confirm,omitempty"`
}

// TailscaleEnableResponse reports whether Tailscale Serve sharing was enabled or needs port confirmation.
type TailscaleEnableResponse struct {
	Enabled        bool                `json:"enabled"`
	Origin         string              `json:"origin,omitempty"`
	TargetOrigin   string              `json:"targetOrigin,omitempty"`
	NeedsConfirm   bool                `json:"needsConfirm,omitempty"`
	SuggestedPort  int                 `json:"suggestedPort,omitempty"`
	ConflictDetail string              `json:"conflictDetail,omitempty"`
	Command        string              `json:"command,omitempty"`
	Settings       NetworkSettingsView `json:"settings"`
}

// TailscaleDisableResponse reports whether Tailscale Serve sharing for Orbit was disabled.
type TailscaleDisableResponse struct {
	Disabled bool                `json:"disabled"`
	Settings NetworkSettingsView `json:"settings"`
}

// DiscoveredHubView represents one reachable Orbit Hub found on Tailscale or local loopback.
type DiscoveredHubView struct {
	Origin      string `json:"origin"`
	HostName    string `json:"hostName"`
	DNSName     string `json:"dnsName,omitempty"`
	DiscoveryID string `json:"discoveryId,omitempty"`
	Version     string `json:"version,omitempty"`
	Via         string `json:"via"`
	IsSelf      bool   `json:"isSelf,omitempty"`
	LatencyMs   int64  `json:"latencyMs"`
}

// NetworkDiscoverResponse reports results of a manual Tailscale / local Orbit discovery scan.
type NetworkDiscoverResponse struct {
	TailscaleAvailable bool                `json:"tailscaleAvailable"`
	TailscaleOnline    bool                `json:"tailscaleOnline"`
	ScannedPeers       int                 `json:"scannedPeers"`
	DurationMs         int64               `json:"durationMs"`
	Hubs               []DiscoveredHubView `json:"hubs"`
}

// CompleteOnboardingRequest marks first-run onboarding completed (or skipped).
type CompleteOnboardingRequest struct {
	Skipped bool `json:"skipped,omitempty"`
}

// CompleteOnboardingResponse returns updated onboarding setup state.
type CompleteOnboardingResponse struct {
	Completed bool            `json:"completed"`
	Setup     SetupStatusView `json:"setup"`
}

// Hebi8AttemptRange records the inclusive SQLite attempt range sealed by a segment node.
type Hebi8AttemptRange struct {
	StartAttemptID string `json:"startAttemptId"`
	EndAttemptID   string `json:"endAttemptId"`
	StartAttemptNo int    `json:"startAttemptNo"`
	EndAttemptNo   int    `json:"endAttemptNo"`
	TurnCount      int    `json:"turnCount"`
}

// Hebi8LineNode is the immutable metadata record for one segment or fold node under <dataDir>/hebi8-line/nodes/.
type Hebi8LineNode struct {
	V                 int                 `json:"v"`
	ID                string              `json:"id"`
	Kind              Hebi8NodeKind       `json:"kind"`
	Seq               int                 `json:"seq"`
	CoversFrom        string              `json:"coversFrom"`
	CoversTo          string              `json:"coversTo"`
	CoversFromMs      int64               `json:"coversFromMs,omitempty"`
	CoversToMs        int64               `json:"coversToMs,omitempty"`
	AttemptRange      *Hebi8AttemptRange  `json:"attemptRange,omitempty"`
	Covers            []string            `json:"covers,omitempty"`
	Level             int                 `json:"level"`
	Title             string              `json:"title"`
	Tags              []string            `json:"tags,omitempty"`
	Adapter           Adapter             `json:"adapter,omitempty"`
	Model             string              `json:"model,omitempty"`
	SummaryQuality    Hebi8SummaryQuality `json:"summaryQuality"`
	LinkedTaskIDs     []string            `json:"linkedTaskIds,omitempty"`
	LinkedDeliveryIDs []string            `json:"linkedDeliveryIds,omitempty"`
	HumanInputIDs     []string            `json:"humanInputIds,omitempty"`
	DecisionIDs       []string            `json:"decisionIds,omitempty"`
	CreatedAt         string              `json:"createdAt"`
	CreatedAtMs       int64               `json:"createdAtMs,omitempty"`
	// Computed view fields populated by API responses (never written into immutable node JSON).
	Pinned     bool   `json:"pinned,omitempty"`
	FoldedInto string `json:"foldedInto,omitempty"`
	Summary    string `json:"summary,omitempty"`
}

// Hebi8LineSummary summarizes the current Fold-Rollover context tree state.
type Hebi8LineSummary struct {
	TotalNodes          int    `json:"totalNodes"`
	SegmentCount        int    `json:"segmentCount"`
	FoldCount           int    `json:"foldCount"`
	PinnedCount         int    `json:"pinnedCount"`
	MaxLevel            int    `json:"maxLevel"`
	PendingTurns        *int   `json:"pendingTurns,omitempty"`
	PendingChars        *int   `json:"pendingChars,omitempty"`
	LastFoldedAt        string `json:"lastFoldedAt,omitempty"`
	LastFoldedAttemptNo int    `json:"lastFoldedAttemptNo,omitempty"`
	ShouldSuggestFold   bool   `json:"shouldSuggestFold,omitempty"`
}

// Hebi8MainResponse is returned by GET /api/hebi8/main.
type Hebi8MainResponse struct {
	Task                      TaskSummary      `json:"task"`
	LineSummary               Hebi8LineSummary `json:"lineSummary"`
	Nodes                     []Hebi8LineNode  `json:"nodes"`
	Pins                      []string         `json:"pins"`
	PendingTurnsSinceLastFold int              `json:"pendingTurnsSinceLastFold"`
	PendingCharsSinceLastFold int              `json:"pendingCharsSinceLastFold"`
	LastHebi8TurnAt           *int64           `json:"lastHebi8TurnAt,omitempty"`
	UpdatedTopLevelTaskCount  int              `json:"updatedTopLevelTaskCount"`
}

// Hebi8FoldRequest optionally supplies a model- or user-authored summary/title/tags when folding.
type Hebi8FoldRequest struct {
	Title   string   `json:"title,omitempty"`
	Summary string   `json:"summary,omitempty"`
	Tags    []string `json:"tags,omitempty"`
}

// Hebi8FoldResponse is returned by POST /api/hebi8/fold.
type Hebi8FoldResponse struct {
	TaskID                    string           `json:"taskId"`
	Segment                   Hebi8LineNode    `json:"segment"`
	Fold                      *Hebi8LineNode   `json:"fold,omitempty"`
	Folds                     []Hebi8LineNode  `json:"folds,omitempty"`
	Nodes                     []Hebi8LineNode  `json:"nodes"`
	Pins                      []string         `json:"pins"`
	LineSummary               Hebi8LineSummary `json:"lineSummary"`
	PendingTurnsSinceLastFold int              `json:"pendingTurnsSinceLastFold"`
	PendingCharsSinceLastFold int              `json:"pendingCharsSinceLastFold"`
}

// Hebi8LineResponse is returned by GET /api/hebi8/line.
type Hebi8LineResponse struct {
	TaskID                    string           `json:"taskId"`
	Nodes                     []Hebi8LineNode  `json:"nodes"`
	Pins                      []string         `json:"pins"`
	LineSummary               Hebi8LineSummary `json:"lineSummary"`
	PendingTurnsSinceLastFold int              `json:"pendingTurnsSinceLastFold"`
	PendingCharsSinceLastFold int              `json:"pendingCharsSinceLastFold"`
}

// Hebi8RawTurn is one raw user/assistant turn reconstructed from SQLite for segment expansion or opening.
type Hebi8RawTurn struct {
	AttemptID      string       `json:"attemptId"`
	AttemptNo      int          `json:"attemptNo"`
	TriggerKind    TriggerKind  `json:"triggerKind,omitempty"`
	State          AttemptState `json:"state"`
	UserPrompt     string       `json:"userPrompt"`
	AssistantReply string       `json:"assistantReply"`
	StartedAt      int64        `json:"startedAt"`
	FinishedAt     *int64       `json:"finishedAt,omitempty"`
}

// Hebi8ExpandResponse is returned by GET /api/hebi8/line/{nodeId}/expand.
type Hebi8ExpandResponse struct {
	Node       Hebi8LineNode   `json:"node"`
	Summary    string          `json:"summary"`
	Children   []Hebi8LineNode `json:"children,omitempty"`
	Turns      []Hebi8RawTurn  `json:"turns,omitempty"`
	TotalTurns int             `json:"totalTurns,omitempty"`
	Offset     int             `json:"offset,omitempty"`
	Limit      int             `json:"limit,omitempty"`
}

// Hebi8PinRequest pins or unpins a node in hebi8-line.
type Hebi8PinRequest struct {
	Pinned bool `json:"pinned"`
}

// Hebi8PinResponse returns the updated pin list after POST /api/hebi8/line/{nodeId}/pin.
type Hebi8PinResponse struct {
	NodeID string   `json:"nodeId"`
	Pinned bool     `json:"pinned"`
	Pins   []string `json:"pins"`
}

// Hebi8InboxItem describes one human-participated non-_pa session tracked for Hebi8 digesting.
type Hebi8InboxItem struct {
	TaskID           string    `json:"taskId"`
	ProjectID        string    `json:"projectId"`
	Title            string    `json:"title"`
	IsChild          bool      `json:"isChild"`
	ParentTaskID     string    `json:"parentTaskId,omitempty"`
	State            TaskState `json:"state"`
	LatestDeliveryID string    `json:"latestDeliveryId,omitempty"`
	LastSummary      string    `json:"lastSummary"`
	LastEventSeq     int64     `json:"lastEventSeq"`
	Hebi8AckSeq      int64     `json:"hebi8AckSeq"`
	LastHumanAt      int64     `json:"lastHumanAt"`
}

// Hebi8InboxResponse is returned by GET /api/hebi8/inbox.
type Hebi8InboxResponse struct {
	Items       []Hebi8InboxItem `json:"items"`
	Alerts      []BusAlertView   `json:"alerts,omitempty"`
	MaxEventSeq int64            `json:"maxEventSeq"`
	UnreadCount int              `json:"unreadCount"`
}

// Hebi8InboxAckRequest acknowledges pending Hebi8 participated inbox items up to upToSeq and/or for taskIds.
// Unbounded full-inbox ack requires All=true when UpToSeq<=0 and TaskIDs is empty.
type Hebi8InboxAckRequest struct {
	UpToSeq int64    `json:"upToSeq,omitempty"`
	TaskIDs []string `json:"taskIds,omitempty"`
	All     bool     `json:"all,omitempty"`
}

// Hebi8InboxAckResponse is returned by POST /api/hebi8/inbox/ack.
type Hebi8InboxAckResponse struct {
	AckedCount  int   `json:"ackedCount"`
	UpToSeq     int64 `json:"upToSeq,omitempty"`
	UnreadCount int   `json:"unreadCount"`
}

// SSHCandidate describes one matched entry from the client's local ~/.ssh/config.
type SSHCandidate struct {
	Alias       string `json:"alias"`
	HostName    string `json:"hostName,omitempty"`
	User        string `json:"user,omitempty"`
	Port        int    `json:"port,omitempty"`
	ProxyJump   string `json:"proxyJump,omitempty"`
	Score       int    `json:"score"`
	MatchReason string `json:"matchReason,omitempty"`
	Reachable   *bool  `json:"reachable,omitempty"`
	LatencyMs   int64  `json:"latencyMs,omitempty"`
}

// SSHCandidatesResponse returns SSH alias candidates resolved from a local ~/.ssh/config.
type SSHCandidatesResponse struct {
	LocalConfigAvailable bool           `json:"localConfigAvailable"`
	Recommended          string         `json:"recommended,omitempty"`
	Candidates           []SSHCandidate `json:"candidates"`
	AllHosts             []string       `json:"allHosts"`
}

// ArchiveTaskRequest configures archiving a task (optionally cancelling an active attempt first).
type ArchiveTaskRequest struct {
	CancelActive bool `json:"cancelActive,omitempty"`
}

// ArchiveTaskResponse returns the updated task summary after archive/unarchive.
type ArchiveTaskResponse struct {
	Task TaskSummary `json:"task"`
}

// DeleteTaskResponse confirms permanent deletion of a task and its cascaded records.
type DeleteTaskResponse struct {
	TaskID    string `json:"taskId"`
	ProjectID string `json:"projectId"`
	Deleted   bool   `json:"deleted"`
}

// RyugiOpenResponse returns freshly ensured Ryugi bindings and target openUrl.
type RyugiOpenResponse struct {
	DeliveryID    string             `json:"deliveryId"`
	OpenURL       string             `json:"openUrl,omitempty"`
	RyugiBindings []RyugiBindingView `json:"ryugiBindings"`
}

// RyugiArtifactContentResponse returns the read-only primary source content of a frozen Ryugi artifact.
type RyugiArtifactContentResponse struct {
	ContentType string `json:"contentType"`
	Filename    string `json:"filename"`
	Locator     string `json:"locator"`
	Text        string `json:"text"`
}

// WorkspacePresence describes the retained global owner presence state (online|sleeping|away|focus).
type WorkspacePresence struct {
	Status    WorkspacePresenceStatus `json:"status"`
	Note      string                  `json:"note,omitempty"`
	UpdatedAt int64                   `json:"updatedAt"`
}

// UpdateWorkspacePresenceRequest updates the retained global owner presence state.
type UpdateWorkspacePresenceRequest struct {
	Status WorkspacePresenceStatus `json:"status"`
	Note   string                  `json:"note,omitempty"`
}

// BusBackplaneResponse combines independent Hub and daemon samples without consuming any items.
type BusBackplaneResponse struct {
	SampledAt       int64                 `json:"sampledAt"`
	BusStatus       BusBackplaneStatus    `json:"busStatus"`
	Presence        WorkspacePresence     `json:"presence"`
	Counts          BusBackplaneCounts    `json:"counts"`
	WakeTickets     []BusWakeTicketView   `json:"wakeTickets"`
	Mailboxes       []BusMailboxView      `json:"mailboxes"`
	Subscriptions   []BusSubscriptionView `json:"subscriptions"`
	Schedules       []BusScheduleView     `json:"schedules"`
	RecentFeedItems []BusFeedItemView     `json:"recentFeedItems"`
	WakeGates       []BusWakeGateView     `json:"wakeGates"`
	ReviewGates     []BusReviewGateView   `json:"reviewGates"`
	Barriers        []BusBarrierView      `json:"barriers"`
	WakeupEdges     []BusWakeupEdgeView   `json:"wakeupEdges"`
	RecentAlerts    []BusAlertView        `json:"recentAlerts"`
	RunnerSpools    []RunnerSpoolView     `json:"runnerSpools"`
	Unavailable     []string              `json:"unavailable"`
}

// BusBackplaneStatus exposes health without connection details or credentials.
type BusBackplaneStatus struct {
	Enabled    bool   `json:"enabled"`
	Healthy    bool   `json:"healthy"`
	Managed    bool   `json:"managed"`
	Mode       string `json:"mode,omitempty"`
	PID        int    `json:"pid,omitempty"`
	InstanceID string `json:"instanceId,omitempty"`
	Fenced     *bool  `json:"fenced,omitempty"`
	Error      string `json:"error,omitempty"`
}

// BusBackplaneCounts omits counts that the daemon could not supply.
type BusBackplaneCounts struct {
	Pending       *int `json:"pending,omitempty"`
	Leased        *int `json:"leased,omitempty"`
	Failed        *int `json:"failed,omitempty"`
	RSSFailing    *int `json:"rssFailing,omitempty"`
	GitHubFailing int  `json:"githubFailing,omitempty"`
	Armed         int  `json:"armed"`
	OpenHopAlerts int  `json:"openHopAlerts"`
}

// BusWakeRunView describes an actual attempt linked to a wake receipt, never
// an inferred result from the ticket's transport state.
type BusWakeRunView struct {
	TaskID    string       `json:"taskId"`
	AttemptID string       `json:"attemptId"`
	State     AttemptState `json:"state"`
	Title     string       `json:"title,omitempty"`
}

type BusWakeTicketView struct {
	Runs          []BusWakeRunView `json:"runs,omitempty"`
	FeedTitles    []string         `json:"feedTitles,omitempty"`
	TicketID      string           `json:"ticketId"`
	MailboxID     string           `json:"mailboxId"`
	TaskTitle     string           `json:"taskTitle,omitempty"`
	ProjectID     string           `json:"projectId,omitempty"`
	ProjectTitle  string           `json:"projectTitle,omitempty"`
	Reason        string           `json:"reason"`
	Priority      string           `json:"priority"`
	State         string           `json:"state"`
	Attempts      int              `json:"attempts"`
	AvailableAtMs int64            `json:"availableAtMs"`
	LeaseUntilMs  int64            `json:"leaseUntilMs,omitempty"`
	LastError     string           `json:"lastError,omitempty"`
	UpdatedAt     int64            `json:"updatedAt"`
}

type BusMailboxView struct {
	MailboxID           string `json:"mailboxId"`
	Title               string `json:"title"`
	MachineID           string `json:"machineId,omitempty"`
	Presence            string `json:"presence"`
	WakePolicy          string `json:"wakePolicy"`
	UnreadDirect        int    `json:"unreadDirect"`
	ActiveSubscriptions *int   `json:"activeSubscriptions,omitempty"`
	CursorLag           *int   `json:"cursorLag,omitempty"`
}

type BusSubscriptionView struct {
	MailboxID  string `json:"mailboxId"`
	TopicID    string `json:"topicId"`
	CursorSeq  int64  `json:"cursorSeq"`
	CursorLag  int    `json:"cursorLag"`
	WakeMode   string `json:"wakeMode"`
	WakeFilter string `json:"wakeFilter"`
}

type BusScheduleView struct {
	ScheduleID     string `json:"scheduleId"`
	OwnerMailboxID string `json:"ownerMailboxId,omitempty"`
	TargetKind     string `json:"targetKind"`
	TargetID       string `json:"targetId"`
	RuleKind       string `json:"ruleKind"`
	IntervalSec    *int   `json:"intervalSec,omitempty"`
	CronExpr       string `json:"cronExpr,omitempty"`
	Timezone       string `json:"timezone,omitempty"`
	Priority       string `json:"priority,omitempty"`
	Title          string `json:"title,omitempty"`
	Body           string `json:"body,omitempty"`
	State          string `json:"state"`
	NextRunAt      *int64 `json:"nextRunAt,omitempty"`
	LastRunAt      *int64 `json:"lastRunAt,omitempty"`
	RunCount       int    `json:"runCount"`
	MaxRuns        int    `json:"maxRuns"`
	TaskTitle      string `json:"taskTitle,omitempty"`
	ProjectID      string `json:"projectId,omitempty"`
	ProjectTitle   string `json:"projectTitle,omitempty"`
}

type BusFeedItemView struct {
	ItemSeq     int64  `json:"itemSeq"`
	TopicID     string `json:"topicId"`
	Severity    string `json:"severity"`
	Title       string `json:"title"`
	PublishedAt int64  `json:"publishedAt"`
	DedupKey    string `json:"dedupKey"`
}

type BusWakeGateView struct {
	GateID            string                    `json:"gateId"`
	Title             string                    `json:"title"`
	TargetMailbox     string                    `json:"targetMailbox"`
	RequiredFacts     []string                  `json:"requiredFacts"`
	SatisfiedFacts    map[string]string         `json:"satisfiedFacts"`
	NotDuringPresence []WorkspacePresenceStatus `json:"notDuringPresence"`
	State             string                    `json:"state"`
	BusDelivered      bool                      `json:"busDelivered"`
	TriggeredAt       *int64                    `json:"triggeredAt,omitempty"`
}

type BusReviewGateView struct {
	ParentTaskID          string   `json:"parentTaskId"`
	WorkerTaskID          string   `json:"workerTaskId"`
	ReviewerTaskID        string   `json:"reviewerTaskId,omitempty"`
	Adapter               Adapter  `json:"adapter"`
	CurrentRound          int      `json:"currentRound"`
	MaxRounds             int      `json:"maxRounds"`
	State                 string   `json:"state"`
	LastVerdictSummary    string   `json:"lastVerdictSummary,omitempty"`
	ArbiterTaskID         string   `json:"arbiterTaskId,omitempty"`
	ArbiterRuling         string   `json:"arbiterRuling,omitempty"`
	ArbiterVerdictSummary string   `json:"arbiterVerdictSummary,omitempty"`
	DisputeSummary        string   `json:"disputeSummary,omitempty"`
	BoundaryViolations    []string `json:"boundaryViolations,omitempty"`
	DeliveryAnatomy       string   `json:"deliveryAnatomy,omitempty"`
	UpdatedAt             int64    `json:"updatedAt"`
}

type BusBarrierView struct {
	ParentTaskID    string   `json:"parentTaskId"`
	BarrierGroup    string   `json:"barrierGroup"`
	TotalCount      int      `json:"totalCount"`
	InFlightCount   int      `json:"inFlightCount"`
	InFlightTaskIDs []string `json:"inFlightTaskIds"`
	ShortCircuit    bool     `json:"shortCircuit"`
	Ready           bool     `json:"ready"`
}

type BusWakeupEdgeView struct {
	EdgeID          string `json:"edgeId"`
	FromTaskID      string `json:"fromTaskId"`
	ToTaskID        string `json:"toTaskId"`
	Kind            string `json:"kind"`
	Policy          string `json:"policy"`
	ForwardDelivery bool   `json:"forwardDelivery"`
}

type BusAlertView struct {
	Seq          int64    `json:"seq"`
	TaskID       string   `json:"taskId"`
	AlertKey     string   `json:"alertKey"`
	Reason       string   `json:"reason"`
	Title        string   `json:"title"`
	Summary      string   `json:"summary"`
	Open         bool     `json:"open"`
	TicketID     string   `json:"ticketId,omitempty"`
	AutoHopCount int      `json:"autoHopCount,omitempty"`
	TraceID      string   `json:"traceId,omitempty"`
	MsgIDs       []string `json:"msgIds"`
	CreatedAt    int64    `json:"createdAt"`
}

// BusMessagePeekResponse reports the mailbox unread total, independent of the page size.
type BusMessagePeekResponse struct {
	Messages        []BusMessagePeekView `json:"messages"`
	RemainingUnread int                  `json:"remainingUnread"`
}

type BusMessagePeekView struct {
	MsgSeq        int64  `json:"msgSeq"`
	MsgID         string `json:"msgId"`
	FromMailboxID string `json:"fromMailboxId"`
	ReplyToMsgID  string `json:"replyToMsgId,omitempty"`
	Body          string `json:"body"`
	NoWake        bool   `json:"noWake"`
	State         string `json:"state"`
	CreatedAt     int64  `json:"createdAt"`
}

// BusSpawnOptions configures a new session in the project named by the target mailbox.
type BusSpawnOptions struct {
	MachineID string   `json:"machineId,omitempty"`
	Adapter   Adapter  `json:"adapter,omitempty"`
	Model     string   `json:"model,omitempty"`
	Effort    string   `json:"effort,omitempty"`
	Title     string   `json:"title,omitempty"`
	Tags      []string `json:"tags,omitempty"`
}

// WebhookMeta contains the non-secret settings supported by webhook sources.
type WebhookMeta struct {
	Spawn *BusSpawnOptions `json:"spawn,omitempty"`
}

// ArmRequestView describes an elevation approval request without exposing pollToken.
type ArmRequestView struct {
	RequestID       string `json:"requestId"`
	MachineID       string `json:"machineId"`
	MachineName     string `json:"machineName"`
	State           string `json:"state"`
	ExpiresAt       int64  `json:"expiresAt"`
	PasskeyEnrolled bool   `json:"passkeyEnrolled"`
	RPID            string `json:"rpId,omitempty"`
	ApproveURL      string `json:"approveUrl,omitempty"`
}

// ArmedMachineView reports an active worker elevation lease.
type ArmedMachineView struct {
	MachineID string `json:"machineId"`
	ExpiresAt int64  `json:"expiresAt"`
}

// ArmStatusResponse returns Passkey enrollment state, caller arm state, and pending requests.
type ArmStatusResponse struct {
	PasskeyEnrolled bool               `json:"passkeyEnrolled"`
	RPID            string             `json:"rpId,omitempty"`
	Origin          string             `json:"origin,omitempty"`
	Armed           bool               `json:"armed,omitempty"`
	ExpiresAt       int64              `json:"expiresAt,omitempty"`
	ArmedMachines   []ArmedMachineView `json:"armedMachines,omitempty"`
	PendingRequests []ArmRequestView   `json:"pendingRequests,omitempty"`
}

// CreateArmRequestBody creates a temporary Passkey elevation request for a worker node.
type CreateArmRequestBody struct {
	MachineID  string `json:"machineId,omitempty"`
	TTLSeconds int    `json:"ttlSeconds,omitempty"`
}

// CreateArmRequestResponse returns the created elevation ticket and private pollToken.
type CreateArmRequestResponse struct {
	RequestID   string `json:"requestId"`
	PollToken   string `json:"pollToken"`
	MachineID   string `json:"machineId"`
	MachineName string `json:"machineName"`
	ApproveURL  string `json:"approveUrl"`
	ExpiresAt   int64  `json:"expiresAt"`
}

// ArmChallengeRequest requests WebAuthn options for registering or verifying a Passkey.
type ArmChallengeRequest struct {
	Purpose    string `json:"purpose"`
	SetupToken string `json:"setupToken,omitempty"`
	RequestID  string `json:"requestId,omitempty"`
	MachineID  string `json:"machineId,omitempty"`
	TTLSeconds int    `json:"ttlSeconds,omitempty"`
}

// ArmChallengeResponse returns WebAuthn ceremony options bound to the server-side challenge cookie.
type ArmChallengeResponse struct {
	Challenge string `json:"challenge"`
	RPID      string `json:"rpId"`
	Origin    string `json:"origin"`
	CredID    string `json:"credId,omitempty"`
	Purpose   string `json:"purpose"`
	MachineID string `json:"machineId,omitempty"`
	RequestID string `json:"requestId,omitempty"`
	ExpiresAt int64  `json:"expiresAt"`
}

// ArmVerifyCredentialResponse holds base64url-encoded WebAuthn response fields.
type ArmVerifyCredentialResponse struct {
	ClientDataJSON    string `json:"clientDataJSON"`
	AttestationObject string `json:"attestationObject,omitempty"`
	AuthenticatorData string `json:"authenticatorData,omitempty"`
	Signature         string `json:"signature,omitempty"`
}

// ArmVerifyCredential wraps a WebAuthn credential payload.
type ArmVerifyCredential struct {
	ID       string                      `json:"id"`
	Response ArmVerifyCredentialResponse `json:"response"`
}

// ArmVerifyRequest submits a signed WebAuthn ceremony response to /api/v1/arm/verify.
type ArmVerifyRequest struct {
	Purpose    string              `json:"purpose,omitempty"`
	SetupToken string              `json:"setupToken,omitempty"`
	RequestID  string              `json:"requestId,omitempty"`
	MachineID  string              `json:"machineId,omitempty"`
	TTLSeconds int                 `json:"ttlSeconds,omitempty"`
	Credential ArmVerifyCredential `json:"credential"`
}

// ArmVerifyResponse reports the outcome of a verified Passkey ceremony.
type ArmVerifyResponse struct {
	OK              bool   `json:"ok"`
	Purpose         string `json:"purpose"`
	RPID            string `json:"rpId,omitempty"`
	MachineID       string `json:"machineId,omitempty"`
	RequestID       string `json:"requestId,omitempty"`
	Armed           bool   `json:"armed,omitempty"`
	ExpiresAt       int64  `json:"expiresAt,omitempty"`
	PasskeyEnrolled bool   `json:"passkeyEnrolled"`
}

// ArmDisarmRequest revokes elevation for a worker machine.
type ArmDisarmRequest struct {
	MachineID string `json:"machineId,omitempty"`
}

// ArmDisarmResponse reports the outcome of a disarm request.
type ArmDisarmResponse struct {
	OK        bool   `json:"ok"`
	MachineID string `json:"machineId"`
	Disarmed  bool   `json:"disarmed"`
}

// ArmSetupLinkResponse returns a short-lived setup URL for enrolling the first Passkey in an external browser.
type ArmSetupLinkResponse struct {
	SetupURL  string `json:"setupUrl"`
	ExpiresAt int64  `json:"expiresAt"`
}

// UpdateTaskSubscriptionRequest toggles explicit human notification subscription for a task.
type UpdateTaskSubscriptionRequest struct {
	Subscribed bool `json:"subscribed"`
}

// AckTaskHumanNotifyRequest advances human_ack_seq for a task independently of hebi8_ack_seq.
type AckTaskHumanNotifyRequest struct {
	UpToSeq int64 `json:"upToSeq,omitempty"`
}

// TaskHumanNotifyStateResponse returns the authoritative human subscription and unread state for a task.
type TaskHumanNotifyStateResponse struct {
	TaskID             string `json:"taskId"`
	HumanSubscribed    bool   `json:"humanSubscribed"`
	HumanUnread        bool   `json:"humanUnread"`
	HumanAckSeq        int64  `json:"humanAckSeq"`
	HumanNotifySeq     int64  `json:"humanNotifySeq"`
	HumanNotifyKind    string `json:"humanNotifyKind,omitempty"`
	HumanNotifySummary string `json:"humanNotifySummary,omitempty"`
}

// VoiceSettingsView describes sanitized Hub-level voice dictation, polish, and TTS settings.
// Plaintext API keys are never exposed in responses.
type VoiceSettingsView struct {
	Provider           VoiceProviderMode `json:"provider"`
	HubNativeAvailable bool              `json:"hubNativeAvailable"`
	EndpointURL        string            `json:"endpointUrl,omitempty"`
	Model              string            `json:"model,omitempty"`
	HasAPIKey          bool              `json:"hasApiKey"`
	CustomVocabulary   string            `json:"customVocabulary,omitempty"`
	PolishEnabled      bool              `json:"polishEnabled"`
	PolishEndpointURL  string            `json:"polishEndpointUrl,omitempty"`
	PolishModel        string            `json:"polishModel,omitempty"`
	TTSEnabled         bool              `json:"ttsEnabled"`
	TTSEndpointURL     string            `json:"ttsEndpointUrl,omitempty"`
	TTSModel           string            `json:"ttsModel,omitempty"`
	TTSVoice           string            `json:"ttsVoice,omitempty"`
	TTSSpokenLang      string            `json:"ttsSpokenLang,omitempty"`
}

// UpdateVoiceSettingsRequest partially updates persisted Hub voice settings.
// Leaving APIKey nil preserves the stored secret; passing an empty string clears it.
type UpdateVoiceSettingsRequest struct {
	Provider          *VoiceProviderMode `json:"provider,omitempty"`
	EndpointURL       *string            `json:"endpointUrl,omitempty"`
	Model             *string            `json:"model,omitempty"`
	APIKey            *string            `json:"apiKey,omitempty"`
	CustomVocabulary  *string            `json:"customVocabulary,omitempty"`
	PolishEnabled     *bool              `json:"polishEnabled,omitempty"`
	PolishEndpointURL *string            `json:"polishEndpointUrl,omitempty"`
	PolishModel       *string            `json:"polishModel,omitempty"`
	TTSEnabled        *bool              `json:"ttsEnabled,omitempty"`
	TTSEndpointURL    *string            `json:"ttsEndpointUrl,omitempty"`
	TTSModel          *string            `json:"ttsModel,omitempty"`
	TTSVoice          *string            `json:"ttsVoice,omitempty"`
	TTSSpokenLang     *string            `json:"ttsSpokenLang,omitempty"`
}

// AudioTranscribeResponse returns plain transcribed text from POST /api/audio/transcribe.
type AudioTranscribeResponse struct {
	Text string `json:"text"`
}

// AudioPolishRequest carries raw dictated text and optional contextual hints for post-dictation cleanup.
type AudioPolishRequest struct {
	Text    string `json:"text"`
	Context string `json:"context,omitempty"`
}

// AudioPolishResponse returns cleaned text from POST /api/audio/polish.
type AudioPolishResponse struct {
	Text string `json:"text"`
}

// AudioSpeechRequest synthesizes natural speech audio via POST /api/audio/speech.
type AudioSpeechRequest struct {
	Input        string   `json:"input"`
	Voice        string   `json:"voice,omitempty"`
	Model        string   `json:"model,omitempty"`
	Instructions string   `json:"instructions,omitempty"`
	Speed        *float64 `json:"speed,omitempty"`
}

// VoiceInterruptNote records where a user interrupted a spoken bus_say bubble so Hub
// can truncate the bubble in place and inform the model what prefix was actually heard.
type VoiceInterruptNote struct {
	EventID     string `json:"eventId"`
	HeardBody   string `json:"heardBody"`
	HeardSpoken string `json:"heardSpoken,omitempty"`
}

// VoiceInterruptRequest truncates a spoken bus_say bubble in place via POST /api/tasks/{taskId}/voice-interrupt,
// or releases an active bus_read standby wait when ReleaseStandby is true.
type VoiceInterruptRequest struct {
	EventID        string `json:"eventId"`
	HeardBody      string `json:"heardBody"`
	HeardSpoken    string `json:"heardSpoken,omitempty"`
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
	ReleaseStandby bool   `json:"releaseStandby,omitempty"`
}

// VoiceInterruptResponse confirms in-place truncation of a spoken bus_say bubble.
type VoiceInterruptResponse struct {
	OK              bool   `json:"ok"`
	EventID         string `json:"eventId"`
	RevisionEventID string `json:"revisionEventId"`
	Seq             int64  `json:"seq"`
}

// VoiceStreamStage tags a speculative voice utterance prefix or end-of-turn commit.
type VoiceStreamStage string

const (
	VoiceStreamPrefix VoiceStreamStage = "prefix"
	VoiceStreamCommit VoiceStreamStage = "commit"
)

var AllVoiceStreamStages = []VoiceStreamStage{
	VoiceStreamPrefix,
	VoiceStreamCommit,
}

func (v VoiceStreamStage) IsValid() bool {
	return slices.Contains(AllVoiceStreamStages, v)
}

// VoiceStreamNote tags a speculative voice prefix or end-of-turn commit so Hub
// can reconcile in-memory bus_say delivery against the sentence tail without schema changes.
type VoiceStreamNote struct {
	UtteranceID string           `json:"utteranceId"`
	Stage       VoiceStreamStage `json:"stage"`
	FullText    string           `json:"fullText,omitempty"`
}

// VoicePrewarmRequest carries optional parameters for POST /api/tasks/{taskId}/voice-prewarm.
type VoicePrewarmRequest struct{}

// VoicePrewarmResponse reports the idempotent outcome of a voice prewarm standby request.
type VoicePrewarmResponse struct {
	OK         bool   `json:"ok"`
	Prewarmed  bool   `json:"prewarmed"`
	AttemptID  string `json:"attemptId,omitempty"`
	Dispatched bool   `json:"dispatched,omitempty"`
}


