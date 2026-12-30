package protocol

import (
	"slices"
	"strings"
)

// TransportMode defines how the Hub communicates with a machine.
type TransportMode string

const (
	TransportLocalWS     TransportMode = "local_ws"
	TransportRemoteWS    TransportMode = "remote_ws"
	TransportSSHOutbound TransportMode = "ssh_outbound"
)

var AllTransportModes = []TransportMode{
	TransportLocalWS,
	TransportRemoteWS,
	TransportSSHOutbound,
}

func (v TransportMode) IsValid() bool { return slices.Contains(AllTransportModes, v) }

// MachineStatus represents the live connectivity status of a machine.
type MachineStatus string

const (
	MachineOnline   MachineStatus = "online"
	MachineOffline  MachineStatus = "offline"
	MachineDegraded MachineStatus = "degraded"
)

var AllMachineStatuses = []MachineStatus{
	MachineOnline,
	MachineOffline,
	MachineDegraded,
}

func (v MachineStatus) IsValid() bool { return slices.Contains(AllMachineStatuses, v) }

// Adapter identifies an execution adapter for a task or attempt.
type Adapter string

const (
	AdapterAgy       Adapter = "agy"
	AdapterClaude    Adapter = "claude"
	AdapterCodex     Adapter = "codex"
	AdapterOpenCode  Adapter = "opencode"
	AdapterPi        Adapter = "pi"
	AdapterSSHDeploy Adapter = "ssh_deploy"
	AdapterManual    Adapter = "manual"
)

var AllAdapters = []Adapter{
	AdapterAgy,
	AdapterClaude,
	AdapterCodex,
	AdapterOpenCode,
	AdapterPi,
	AdapterSSHDeploy,
	AdapterManual,
}

func (v Adapter) IsValid() bool { return slices.Contains(AllAdapters, v) }

// SessionAdapter identifies adapters that back persistent ACP agent sessions.
type SessionAdapter string

const (
	SessionAdapterAgy      SessionAdapter = "agy"
	SessionAdapterClaude   SessionAdapter = "claude"
	SessionAdapterCodex    SessionAdapter = "codex"
	SessionAdapterOpenCode SessionAdapter = "opencode"
	SessionAdapterPi       SessionAdapter = "pi"
)

var AllSessionAdapters = []SessionAdapter{
	SessionAdapterAgy,
	SessionAdapterClaude,
	SessionAdapterCodex,
	SessionAdapterOpenCode,
	SessionAdapterPi,
}

func (v SessionAdapter) IsValid() bool { return slices.Contains(AllSessionAdapters, v) }

// Phase1ImplementedSessionAdapters lists session adapters with real runtime ACP drivers.
var Phase1ImplementedSessionAdapters = []Adapter{
	AdapterAgy,
	AdapterClaude,
	AdapterCodex,
	AdapterOpenCode,
	AdapterPi,
}

// IsSessionAdapterImplemented reports whether a session adapter has a real runtime driver.
func IsSessionAdapterImplemented(a Adapter) bool {
	return slices.Contains(Phase1ImplementedSessionAdapters, a)
}

// TaskState represents the lifecycle state of a logical task.
type TaskState string

const (
	TaskStateQueued          TaskState = "queued"
	TaskStateWaitingResource TaskState = "waiting_resource"
	TaskStateRunning         TaskState = "running"
	TaskStateWaitingApproval TaskState = "waiting_approval"
	TaskStateInReview        TaskState = "in_review"
	TaskStateDone            TaskState = "done"
	TaskStateFailed          TaskState = "failed"
	TaskStateCancelled       TaskState = "cancelled"
)

var AllTaskStates = []TaskState{
	TaskStateQueued,
	TaskStateWaitingResource,
	TaskStateRunning,
	TaskStateWaitingApproval,
	TaskStateInReview,
	TaskStateDone,
	TaskStateFailed,
	TaskStateCancelled,
}

func (v TaskState) IsValid() bool { return slices.Contains(AllTaskStates, v) }

// TaskCreatedBy records who created a task.
type TaskCreatedBy string

const (
	TaskCreatedByHuman      TaskCreatedBy = "human"
	TaskCreatedByPA         TaskCreatedBy = "pa"
	TaskCreatedByAnnotation TaskCreatedBy = "annotation"
	TaskCreatedByTemplate   TaskCreatedBy = "template"
	TaskCreatedByCLI        TaskCreatedBy = "cli"
)

var AllTaskCreatedBy = []TaskCreatedBy{
	TaskCreatedByHuman,
	TaskCreatedByPA,
	TaskCreatedByAnnotation,
	TaskCreatedByTemplate,
	TaskCreatedByCLI,
}

func (v TaskCreatedBy) IsValid() bool { return slices.Contains(AllTaskCreatedBy, v) }

// SessionRuntimeState tracks an underlying ACP worker session lifecycle.
type SessionRuntimeState string

const (
	SessionStarting   SessionRuntimeState = "starting"
	SessionLive       SessionRuntimeState = "live"
	SessionClosing    SessionRuntimeState = "closing"
	SessionIdleClosed SessionRuntimeState = "idle_closed"
	SessionDead       SessionRuntimeState = "dead"
)

var AllSessionRuntimeStates = []SessionRuntimeState{
	SessionStarting,
	SessionLive,
	SessionClosing,
	SessionIdleClosed,
	SessionDead,
}

func (v SessionRuntimeState) IsValid() bool { return slices.Contains(AllSessionRuntimeStates, v) }

// TriggerKind classifies why an attempt was started.
type TriggerKind string

const (
	TriggerInitial         TriggerKind = "initial"
	TriggerFollowup        TriggerKind = "followup"
	TriggerAnnotationBatch TriggerKind = "annotation_batch"
	TriggerRetry           TriggerKind = "retry"
	TriggerDeploy          TriggerKind = "deploy"
	TriggerWorkspaceImport TriggerKind = "workspace_import"
	TriggerManualImport    TriggerKind = "manual_import"
	TriggerChildResult     TriggerKind = "child_result"
	TriggerRolloverSeal    TriggerKind = "rollover_seal"
	TriggerRolloverRenew   TriggerKind = "rollover_renew"
	TriggerVoicePrewarm    TriggerKind = "voice_prewarm"
)

var AllTriggerKinds = []TriggerKind{
	TriggerInitial,
	TriggerFollowup,
	TriggerAnnotationBatch,
	TriggerRetry,
	TriggerDeploy,
	TriggerWorkspaceImport,
	TriggerManualImport,
	TriggerChildResult,
	TriggerRolloverSeal,
	TriggerRolloverRenew,
	TriggerVoicePrewarm,
}

func (v TriggerKind) IsValid() bool { return slices.Contains(AllTriggerKinds, v) }

// IsInternalRollover reports whether the trigger belongs to a hidden rollover :seal or :renew turn.
func (v TriggerKind) IsInternalRollover() bool {
	return v == TriggerRolloverSeal || v == TriggerRolloverRenew
}

// DeployPhase tracks resumable SSH deployment phases.
type DeployPhase string

const (
	DeployPhaseAwaitingApproval DeployPhase = "awaiting_approval"
	DeployPhasePushing          DeployPhase = "pushing"
	DeployPhaseSwitching        DeployPhase = "switching"
	DeployPhaseVerifying        DeployPhase = "verifying"
	DeployPhaseDone             DeployPhase = "done"
)

var AllDeployPhases = []DeployPhase{
	DeployPhaseAwaitingApproval,
	DeployPhasePushing,
	DeployPhaseSwitching,
	DeployPhaseVerifying,
	DeployPhaseDone,
}

func (v DeployPhase) IsValid() bool { return slices.Contains(AllDeployPhases, v) }

// AttemptState represents the single-source attempt state machine.
type AttemptState string

const (
	AttemptLeased            AttemptState = "leased"
	AttemptPreparing         AttemptState = "preparing"
	AttemptWaitingResource   AttemptState = "waiting_resource"
	AttemptRunning           AttemptState = "running"
	AttemptSwarmMonitoring   AttemptState = "swarm_monitoring"
	AttemptWaitingApproval   AttemptState = "waiting_approval"
	AttemptSucceeded         AttemptState = "succeeded"
	AttemptNeedsVerification AttemptState = "needs_verification"
	AttemptFailed            AttemptState = "failed"
	AttemptExpired           AttemptState = "expired"
	AttemptCancelled         AttemptState = "cancelled"
)

var AllAttemptStates = []AttemptState{
	AttemptLeased,
	AttemptPreparing,
	AttemptWaitingResource,
	AttemptRunning,
	AttemptSwarmMonitoring,
	AttemptWaitingApproval,
	AttemptSucceeded,
	AttemptNeedsVerification,
	AttemptFailed,
	AttemptExpired,
	AttemptCancelled,
}

// ActiveAttemptStates are states where an attempt holds exclusivity on its task & session.
var ActiveAttemptStates = []AttemptState{
	AttemptLeased,
	AttemptPreparing,
	AttemptWaitingResource,
	AttemptRunning,
	AttemptSwarmMonitoring,
	AttemptWaitingApproval,
}

// ActiveDeployAttemptStates are states where an ssh_deploy attempt holds exclusivity on target_env.
var ActiveDeployAttemptStates = []AttemptState{
	AttemptLeased,
	AttemptPreparing,
	AttemptRunning,
}

func (v AttemptState) IsValid() bool { return slices.Contains(AllAttemptStates, v) }

// ResumeState remembers which state to return to after pending approvals resolve.
type ResumeState string

const (
	ResumeStateRunning         ResumeState = "running"
	ResumeStateSwarmMonitoring ResumeState = "swarm_monitoring"
)

var AllResumeStates = []ResumeState{
	ResumeStateRunning,
	ResumeStateSwarmMonitoring,
}

func (v ResumeState) IsValid() bool { return slices.Contains(AllResumeStates, v) }

// SessionResetReason records why a continuing task opened a fresh provider session instead of reusing warm cache.
type SessionResetReason string

const (
	SessionResetResumeFallback   SessionResetReason = "resume_fallback"
	SessionResetWorktreeSwitched SessionResetReason = "worktree_switched"
	SessionResetCrossAdapter     SessionResetReason = "cross_adapter"
	SessionResetRollover         SessionResetReason = "rollover"
	SessionResetNewSession       SessionResetReason = "new_session"
)

var AllSessionResetReasons = []SessionResetReason{
	SessionResetResumeFallback,
	SessionResetWorktreeSwitched,
	SessionResetCrossAdapter,
	SessionResetRollover,
	SessionResetNewSession,
}

func (v SessionResetReason) IsValid() bool { return slices.Contains(AllSessionResetReasons, v) }

// CompletionSource records how an attempt concluded.
type CompletionSource string

const (
	CompletionExplicitDeliver CompletionSource = "explicit_deliver"
	CompletionPromptEndTurn   CompletionSource = "prompt_end_turn"
	CompletionQuietTimeout    CompletionSource = "quiet_timeout"
	CompletionSSHVerified     CompletionSource = "ssh_verified"
	CompletionManualImport    CompletionSource = "manual_import"
)

var AllCompletionSources = []CompletionSource{
	CompletionExplicitDeliver,
	CompletionPromptEndTurn,
	CompletionQuietTimeout,
	CompletionSSHVerified,
	CompletionManualImport,
}

func (v CompletionSource) IsValid() bool { return slices.Contains(AllCompletionSources, v) }

// PendingInputKind classifies queued task inputs.
type PendingInputKind string

const (
	PendingInputFollowup        PendingInputKind = "followup"
	PendingInputAnnotationBatch PendingInputKind = "annotation_batch"
)

var AllPendingInputKinds = []PendingInputKind{
	PendingInputFollowup,
	PendingInputAnnotationBatch,
}

func (v PendingInputKind) IsValid() bool { return slices.Contains(AllPendingInputKinds, v) }

// PendingInputState tracks lifecycle of queued task inputs.
type PendingInputState string

const (
	PendingInputQueued     PendingInputState = "queued"
	PendingInputDispatched PendingInputState = "dispatched"
	PendingInputCancelled  PendingInputState = "cancelled"
)

var AllPendingInputStates = []PendingInputState{
	PendingInputQueued,
	PendingInputDispatched,
	PendingInputCancelled,
}

func (v PendingInputState) IsValid() bool { return slices.Contains(AllPendingInputStates, v) }

// DeliveryKind classifies immutable deliveries.
type DeliveryKind string

const (
	DeliveryCodeDiff          DeliveryKind = "code_diff"
	DeliveryRyugiArtifact     DeliveryKind = "ryugi_artifact"
	DeliveryMixed             DeliveryKind = "mixed"
	DeliveryDeployReceipt     DeliveryKind = "deploy_receipt"
	DeliveryWorkspaceSnapshot DeliveryKind = "workspace_snapshot"
)

var AllDeliveryKinds = []DeliveryKind{
	DeliveryCodeDiff,
	DeliveryRyugiArtifact,
	DeliveryMixed,
	DeliveryDeployReceipt,
	DeliveryWorkspaceSnapshot,
}

func (v DeliveryKind) IsValid() bool { return slices.Contains(AllDeliveryKinds, v) }

// RyugiSyncState tracks independent Ryugi frozen snapshot export & registration status.
type RyugiSyncState string

const (
	RyugiSyncNone    RyugiSyncState = "none"
	RyugiSyncPending RyugiSyncState = "pending"
	RyugiSyncReady   RyugiSyncState = "ready"
	RyugiSyncFailed  RyugiSyncState = "failed"
)

var AllRyugiSyncStates = []RyugiSyncState{
	RyugiSyncNone,
	RyugiSyncPending,
	RyugiSyncReady,
	RyugiSyncFailed,
}

func (v RyugiSyncState) IsValid() bool { return slices.Contains(AllRyugiSyncStates, v) }

// AnnotationSource identifies where an annotation originated.
type AnnotationSource string

const (
	AnnotationSourceRyugi       AnnotationSource = "ryugi"
	AnnotationSourceDiffDrawer  AnnotationSource = "diff_drawer"
	AnnotationSourceMobileInbox AnnotationSource = "mobile_inbox"
)

var AllAnnotationSources = []AnnotationSource{
	AnnotationSourceRyugi,
	AnnotationSourceDiffDrawer,
	AnnotationSourceMobileInbox,
}

func (v AnnotationSource) IsValid() bool { return slices.Contains(AllAnnotationSources, v) }

// AnnotationStatus tracks the lifecycle of an annotation.
type AnnotationStatus string

const (
	AnnotationOpen      AnnotationStatus = "open"
	AnnotationQueued    AnnotationStatus = "queued"
	AnnotationAddressed AnnotationStatus = "addressed"
	AnnotationWontfix   AnnotationStatus = "wontfix"
	AnnotationStale     AnnotationStatus = "stale"
)

var AllAnnotationStatuses = []AnnotationStatus{
	AnnotationOpen,
	AnnotationQueued,
	AnnotationAddressed,
	AnnotationWontfix,
	AnnotationStale,
}

func (v AnnotationStatus) IsValid() bool { return slices.Contains(AllAnnotationStatuses, v) }

// ApprovalKind classifies approval requests.
type ApprovalKind string

const (
	ApprovalACPToolPermission ApprovalKind = "acp_tool_permission"
	ApprovalACPElicitation    ApprovalKind = "acp_elicitation"
	ApprovalHetzDeploy        ApprovalKind = "hetz_deploy"
	ApprovalExternalAction    ApprovalKind = "external_action"
)

var AllApprovalKinds = []ApprovalKind{
	ApprovalACPToolPermission,
	ApprovalACPElicitation,
	ApprovalHetzDeploy,
	ApprovalExternalAction,
}

func (v ApprovalKind) IsValid() bool { return slices.Contains(AllApprovalKinds, v) }

// ElicitationAction represents the user's response action for an ACP elicitation/create request.
type ElicitationAction string

const (
	ElicitationActionAccept  ElicitationAction = "accept"
	ElicitationActionDecline ElicitationAction = "decline"
	ElicitationActionCancel  ElicitationAction = "cancel"
)

var AllElicitationActions = []ElicitationAction{
	ElicitationActionAccept,
	ElicitationActionDecline,
	ElicitationActionCancel,
}

func (v ElicitationAction) IsValid() bool { return slices.Contains(AllElicitationActions, v) }

// ApprovalRequestedBy identifies the requester of an approval.
type ApprovalRequestedBy string

const (
	ApprovalRequestedByAgent ApprovalRequestedBy = "agent"
	ApprovalRequestedByPA    ApprovalRequestedBy = "pa"
	ApprovalRequestedByHuman ApprovalRequestedBy = "human"
)

var AllApprovalRequestedBy = []ApprovalRequestedBy{
	ApprovalRequestedByAgent,
	ApprovalRequestedByPA,
	ApprovalRequestedByHuman,
}

func (v ApprovalRequestedBy) IsValid() bool { return slices.Contains(AllApprovalRequestedBy, v) }

// ApprovalState tracks the strict approval delivery & crash-window state machine.
type ApprovalState string

const (
	ApprovalPending                 ApprovalState = "pending"
	ApprovalApprovedPendingDelivery ApprovalState = "approved_pending_delivery"
	ApprovalRejectedPendingDelivery ApprovalState = "rejected_pending_delivery"
	ApprovalConsumedAllowed         ApprovalState = "consumed_allowed"
	ApprovalConsumedRejected        ApprovalState = "consumed_rejected"
	ApprovalUncertain               ApprovalState = "uncertain"
	ApprovalExpired                 ApprovalState = "expired"
)

var AllApprovalStates = []ApprovalState{
	ApprovalPending,
	ApprovalApprovedPendingDelivery,
	ApprovalRejectedPendingDelivery,
	ApprovalConsumedAllowed,
	ApprovalConsumedRejected,
	ApprovalUncertain,
	ApprovalExpired,
}

func (v ApprovalState) IsValid() bool { return slices.Contains(AllApprovalStates, v) }

// ApprovalDecidedBy restricts who may decide approvals ('pa' is explicitly disallowed).
type ApprovalDecidedBy string

const (
	ApprovalDecidedByHuman  ApprovalDecidedBy = "human"
	ApprovalDecidedByPolicy ApprovalDecidedBy = "policy"
)

var AllApprovalDecidedBy = []ApprovalDecidedBy{
	ApprovalDecidedByHuman,
	ApprovalDecidedByPolicy,
}

func (v ApprovalDecidedBy) IsValid() bool { return slices.Contains(AllApprovalDecidedBy, v) }

// ActorKind identifies the actor recorded on unified event log rows.
type ActorKind string

const (
	ActorHuman  ActorKind = "human"
	ActorAgent  ActorKind = "agent"
	ActorRunner ActorKind = "runner"
	ActorPA     ActorKind = "pa"
	ActorRyugi  ActorKind = "ryugi"
	ActorSystem ActorKind = "system"
)

var AllActorKinds = []ActorKind{
	ActorHuman,
	ActorAgent,
	ActorRunner,
	ActorPA,
	ActorRyugi,
	ActorSystem,
}

func (v ActorKind) IsValid() bool { return slices.Contains(AllActorKinds, v) }

// EventVisibility separates high-signal events from high-frequency raw ACP telemetry.
type EventVisibility string

const (
	VisibilityTimeline EventVisibility = "timeline"
	VisibilityInbox    EventVisibility = "inbox"
	VisibilityAudit    EventVisibility = "audit"
	VisibilityRawACP   EventVisibility = "raw_acp"
)

var AllEventVisibilities = []EventVisibility{
	VisibilityTimeline,
	VisibilityInbox,
	VisibilityAudit,
	VisibilityRawACP,
}

func (v EventVisibility) IsValid() bool { return slices.Contains(AllEventVisibilities, v) }

// InboxCategory enforces strict low-noise admission into inbox_items.
type InboxCategory string

const (
	InboxApprovalPending InboxCategory = "approval_pending"
	InboxDeliveryReview  InboxCategory = "delivery_review"
	InboxTaskBlocked     InboxCategory = "task_blocked"
	InboxMemoryConflict  InboxCategory = "memory_conflict"
)

var AllInboxCategories = []InboxCategory{
	InboxApprovalPending,
	InboxDeliveryReview,
	InboxTaskBlocked,
	InboxMemoryConflict,
}

func (v InboxCategory) IsValid() bool { return slices.Contains(AllInboxCategories, v) }

// InboxState tracks open/resolved/dismissed inbox items.
type InboxState string

const (
	InboxOpen      InboxState = "open"
	InboxResolved  InboxState = "resolved"
	InboxDismissed InboxState = "dismissed"
)

var AllInboxStates = []InboxState{
	InboxOpen,
	InboxResolved,
	InboxDismissed,
}

func (v InboxState) IsValid() bool { return slices.Contains(AllInboxStates, v) }

// EventKind enumerates canonical event types stored in events.kind.
type EventKind string

type AgentSlashCommandSource string

const (
	SlashCommandSourceACP   AgentSlashCommandSource = "acp"
	SlashCommandSourceOrbit AgentSlashCommandSource = "orbit"
)

var AllAgentSlashCommandSources = []AgentSlashCommandSource{SlashCommandSourceACP, SlashCommandSourceOrbit}

const (
	EventTaskCreated             EventKind = "task.created"
	EventTaskUpdated             EventKind = "task.updated"
	EventTaskStateChanged        EventKind = "task.state_changed"
	EventTaskBlocked             EventKind = "task.blocked"
	EventTaskCancelled           EventKind = "task.cancelled"
	EventTaskArchived            EventKind = "task.archived"
	EventTaskUnarchived          EventKind = "task.unarchived"
	EventTaskDeleted             EventKind = "task.deleted"
	EventAttemptStarted          EventKind = "attempt.started"
	EventAttemptStateChanged     EventKind = "attempt.state_changed"
	EventAttemptInputInjected    EventKind = "attempt.input_injected"
	EventAttemptFinished         EventKind = "attempt.finished"
	EventResourceWaiting         EventKind = "resource.waiting"
	EventResourceAcquired        EventKind = "resource.acquired"
	EventDeliveryPublished       EventKind = "delivery.published"
	EventDeliveryVerified        EventKind = "delivery.verified"
	EventDeliveryRyugiUpdated    EventKind = "delivery.ryugi_updated"
	EventDeliveryReviewCompleted EventKind = "delivery.review_completed"
	EventDeliveryReviewReopened  EventKind = "delivery.review_reopened"
	EventAnnotationCreated       EventKind = "annotation.created"
	EventAnnotationAddressed     EventKind = "annotation.addressed"
	EventApprovalRequested       EventKind = "approval.requested"
	EventApprovalDecided         EventKind = "approval.decided"
	EventApprovalExpired         EventKind = "approval.expired"
	EventApprovalConsumed        EventKind = "approval.consumed"
	EventDeployStarted           EventKind = "deploy.started"
	EventDeployVerified          EventKind = "deploy.verified"
	EventDeployFailed            EventKind = "deploy.failed"
	EventACPMessageBatch         EventKind = "acp.message_batch"
	EventACPThoughtBatch         EventKind = "acp.thought_batch"
	EventACPToolCall             EventKind = "acp.tool_call"
	EventACPToolCallUpdate       EventKind = "acp.tool_call_update"
	EventACPUnsolicitedUpdate    EventKind = "acp.unsolicited_update"
	EventACPUsage                EventKind = "acp.usage"
	EventACPCommandsUpdate       EventKind = "acp.commands_update"
	EventACPCompactDone          EventKind = "acp.compact_done"
	EventACPCompactDetected      EventKind = "acp.compact_detected"
	EventSessionRollover         EventKind = "session.rollover"
	EventContextDecision         EventKind = "context.decision"
	EventContextGoal             EventKind = "context.goal"
	EventBusReaction             EventKind = "bus.reaction"
	EventPATurn                  EventKind = "pa.turn"
	EventPAActionExecuted        EventKind = "pa.action_executed"
	EventPAThreadCreated         EventKind = "pa.thread_created"
	EventBoardMessagePosted      EventKind = "board.message_posted"
	EventBoardMemberUpdated      EventKind = "board.member_updated"
	EventQueueUpdated            EventKind = "queue.updated"
	EventTaskProjectBound        EventKind = "task.project_bound"
	EventTaskRenamed             EventKind = "task.renamed"
	EventTaskSourceAdded         EventKind = "task.source_added"
	EventTaskSourceRemoved       EventKind = "task.source_removed"
	EventMachineStateChanged     EventKind = "machine.state_changed"
	EventPairingUpdated          EventKind = "pairing.updated"
	EventMachineAgentsUpdated    EventKind = "machine.agents_updated"
	EventProjectChanged          EventKind = "project.changed"
	EventNetworkSettingsChanged  EventKind = "network.settings_changed"
	EventHebi8Folded             EventKind = "hebi8.folded"
	EventTaskChildSpawned        EventKind = "task.child_spawned"
	EventTaskChildUpdated        EventKind = "task.child_updated"
	EventTaskChildReceipt        EventKind = "task.child_receipt"
	EventTasksSeenUpdated        EventKind = "task.seen_updated"
	EventTaskHumanNotifyUpdated  EventKind = "task.human_notify_updated"
	EventDelegationSent          EventKind = "delegation.sent"
	EventAgentAuthUpdated        EventKind = "agent.auth_updated"
	EventHebi8InboxAcked         EventKind = "hebi8.inbox_acked"
	EventBusStateChanged          EventKind = "bus.state_changed"
	EventVoiceSettingsChanged     EventKind = "voice.settings_changed"
	EventCompanionSettingsChanged EventKind = "settings.companion_changed"
)

var AllEventKinds = []EventKind{
	EventTaskCreated,
	EventTaskUpdated,
	EventTaskStateChanged,
	EventTaskBlocked,
	EventTaskCancelled,
	EventTaskArchived,
	EventTaskUnarchived,
	EventTaskDeleted,
	EventAttemptStarted,
	EventAttemptStateChanged,
	EventAttemptInputInjected,
	EventAttemptFinished,
	EventResourceWaiting,
	EventResourceAcquired,
	EventDeliveryPublished,
	EventDeliveryVerified,
	EventDeliveryRyugiUpdated,
	EventDeliveryReviewCompleted,
	EventDeliveryReviewReopened,
	EventAnnotationCreated,
	EventAnnotationAddressed,
	EventApprovalRequested,
	EventApprovalDecided,
	EventApprovalExpired,
	EventApprovalConsumed,
	EventDeployStarted,
	EventDeployVerified,
	EventDeployFailed,
	EventACPMessageBatch,
	EventACPThoughtBatch,
	EventACPToolCall,
	EventACPToolCallUpdate,
	EventACPUnsolicitedUpdate,
	EventACPUsage,
	EventACPCommandsUpdate,
	EventACPCompactDone,
	EventACPCompactDetected,
	EventSessionRollover,
	EventContextDecision,
	EventContextGoal,
	EventBusReaction,
	EventPATurn,
	EventPAActionExecuted,
	EventPAThreadCreated,
	EventBoardMessagePosted,
	EventBoardMemberUpdated,
	EventQueueUpdated,
	EventTaskProjectBound,
	EventTaskRenamed,
	EventTaskSourceAdded,
	EventTaskSourceRemoved,
	EventMachineStateChanged,
	EventPairingUpdated,
	EventMachineAgentsUpdated,
	EventProjectChanged,
	EventNetworkSettingsChanged,
	EventHebi8Folded,
	EventTaskChildSpawned,
	EventTaskChildUpdated,
	EventTaskChildReceipt,
	EventTasksSeenUpdated,
	EventTaskHumanNotifyUpdated,
	EventDelegationSent,
	EventAgentAuthUpdated,
	EventHebi8InboxAcked,
	EventBusStateChanged,
	EventVoiceSettingsChanged,
	EventCompanionSettingsChanged,
}

// IDEScheme defines supported URI schemes for one-click IDE jump.
type IDEScheme string

const (
	IDECursor      IDEScheme = "cursor"
	IDEVSCode      IDEScheme = "vscode"
	IDEZed         IDEScheme = "zed"
	IDEAntigravity IDEScheme = "antigravity"
)

var AllIDESchemes = []IDEScheme{
	IDECursor,
	IDEVSCode,
	IDEZed,
	IDEAntigravity,
}

func (v IDEScheme) IsValid() bool { return slices.Contains(AllIDESchemes, v) }

// WSMessageType identifies server-to-client WebSocket frame kinds.
type WSMessageType string

const (
	WSMessageReplay         WSMessageType = "replay"
	WSMessageReplayEnd      WSMessageType = "replay_end"
	WSMessageEvent          WSMessageType = "event"
	WSMessagePing           WSMessageType = "ping"
	WSMessagePong           WSMessageType = "pong"
	WSMessageWatchAck       WSMessageType = "watch_ack"
	WSMessageHubMigrated    WSMessageType = "hub.migrated"
	WSMessageAgentAuth      WSMessageType = "agent_auth"
	WSMessageUpdatesChanged WSMessageType = "updates.changed"
)

var AllWSMessageTypes = []WSMessageType{
	WSMessageReplay,
	WSMessageReplayEnd,
	WSMessageEvent,
	WSMessagePing,
	WSMessagePong,
	WSMessageWatchAck,
	WSMessageHubMigrated,
	WSMessageAgentAuth,
	WSMessageUpdatesChanged,
}

// WSClientMessageType identifies client-to-server WebSocket control frame kinds on /ws/client.
type WSClientMessageType string

const (
	WSClientWatchAttempts WSClientMessageType = "watch_attempts"
	WSClientPing          WSClientMessageType = "ping"
)

var AllWSClientMessageTypes = []WSClientMessageType{
	WSClientWatchAttempts,
	WSClientPing,
}

// Built-in virtual project identifiers for project-less free chat and PA sessions.
const (
	ScratchProjectID           = "_scratch"
	ScratchProjectDisplayName  = "自由 Chat"
	ScratchProjectRepoIdentity = "scratch:local"

	PAProjectID           = "_pa"
	PAProjectDisplayName  = "Hebi8"
	PAProjectRepoIdentity = "pa:local"
)

// Hebi8NodeKind distinguishes raw segment nodes from higher-level folded nodes in hebi8-line.
type Hebi8NodeKind string

const (
	Hebi8NodeSegment Hebi8NodeKind = "segment"
	Hebi8NodeFold    Hebi8NodeKind = "fold"
)

var AllHebi8NodeKinds = []Hebi8NodeKind{
	Hebi8NodeSegment,
	Hebi8NodeFold,
}

func (v Hebi8NodeKind) IsValid() bool { return slices.Contains(AllHebi8NodeKinds, v) }

// Hebi8SummaryQuality records whether a node summary was model/user written or deterministically synthesized.
type Hebi8SummaryQuality string

const (
	Hebi8SummaryWritten  Hebi8SummaryQuality = "written"
	Hebi8SummaryFallback Hebi8SummaryQuality = "fallback"
)

var AllHebi8SummaryQualities = []Hebi8SummaryQuality{
	Hebi8SummaryWritten,
	Hebi8SummaryFallback,
}

func (v Hebi8SummaryQuality) IsValid() bool { return slices.Contains(AllHebi8SummaryQualities, v) }

// IsVirtualProjectID reports whether projectID is a built-in non-repository virtual project (_scratch or _pa).
func IsVirtualProjectID(projectID string) bool {
	return projectID == ScratchProjectID || projectID == PAProjectID
}

// RunnerWSMessageType identifies bidirectional Hub <-> Runner WebSocket frame kinds.
type RunnerWSMessageType string

const (
	RunnerMsgHello           RunnerWSMessageType = "runner.hello"
	RunnerMsgHubWelcome      RunnerWSMessageType = "hub.welcome"
	RunnerMsgAttemptDispatch RunnerWSMessageType = "attempt.dispatch"
	RunnerMsgAttemptCancel   RunnerWSMessageType = "attempt.cancel"
	RunnerMsgAttemptInject   RunnerWSMessageType = "attempt.inject"
	RunnerMsgApprovalDecide  RunnerWSMessageType = "approval.decision"
	RunnerMsgSessionClose    RunnerWSMessageType = "session.close"
	RunnerMsgHeartbeat       RunnerWSMessageType = "runner.heartbeat"
	RunnerMsgHeartbeatAck    RunnerWSMessageType = "hub.heartbeat_ack"
	RunnerMsgOutboxBatch     RunnerWSMessageType = "attempt.outbox_batch"
	RunnerMsgOutboxAck       RunnerWSMessageType = "hub.outbox_ack"
	RunnerMsgConfig          RunnerWSMessageType = "runner.config"
	RunnerMsgRPC             RunnerWSMessageType = "runner.rpc"
	RunnerMsgAgentsReport    RunnerWSMessageType = "runner.agents_report"
	RunnerMsgQuotasReport    RunnerWSMessageType = "runner.quotas_report"
	RunnerMsgSessionTitle    RunnerWSMessageType = "runner.session_title"
	RunnerMsgHubMigrated     RunnerWSMessageType = "hub.migrated"
	RunnerMsgAgentAuthUpdate RunnerWSMessageType = "runner.agent_auth_update"
	RunnerMsgRPCResult       RunnerWSMessageType = "runner.rpc_result"
	RunnerMsgUpdateProgress  RunnerWSMessageType = "runner.update_progress"
	RunnerMsgBgCancelTask    RunnerWSMessageType = "bg.cancel_task"
)

var AllRunnerWSMessageTypes = []RunnerWSMessageType{
	RunnerMsgHello,
	RunnerMsgHubWelcome,
	RunnerMsgAttemptDispatch,
	RunnerMsgAttemptCancel,
	RunnerMsgAttemptInject,
	RunnerMsgApprovalDecide,
	RunnerMsgSessionClose,
	RunnerMsgHeartbeat,
	RunnerMsgHeartbeatAck,
	RunnerMsgOutboxBatch,
	RunnerMsgOutboxAck,
	RunnerMsgConfig,
	RunnerMsgRPC,
	RunnerMsgAgentsReport,
	RunnerMsgQuotasReport,
	RunnerMsgSessionTitle,
	RunnerMsgAgentAuthUpdate,
	RunnerMsgRPCResult,
	RunnerMsgUpdateProgress,
	RunnerMsgHubMigrated,
	RunnerMsgBgCancelTask,
}

func (v RunnerWSMessageType) IsValid() bool { return slices.Contains(AllRunnerWSMessageTypes, v) }

// OutboxFrameType classifies items carried in ordered attempt.outbox_batch frames.
type OutboxFrameType string

const (
	OutboxFrameEvents            OutboxFrameType = "events"
	OutboxFrameState             OutboxFrameType = "state"
	OutboxFrameApprovalRequest   OutboxFrameType = "approval_request"
	OutboxFrameApprovalAck       OutboxFrameType = "approval_ack"
	OutboxFrameDeliveryPublished OutboxFrameType = "delivery_published"
	OutboxFrameBoardMessage      OutboxFrameType = "board_message"
	OutboxFrameBoardMember       OutboxFrameType = "board_member"
	OutboxFrameBoardAck          OutboxFrameType = "board_message_ack"
	OutboxFrameInputInjected     OutboxFrameType = "input_injected"
)

var AllOutboxFrameTypes = []OutboxFrameType{
	OutboxFrameEvents,
	OutboxFrameState,
	OutboxFrameApprovalRequest,
	OutboxFrameApprovalAck,
	OutboxFrameDeliveryPublished,
	OutboxFrameBoardMessage,
	OutboxFrameBoardMember,
	OutboxFrameBoardAck,
	OutboxFrameInputInjected,
}

func (v OutboxFrameType) IsValid() bool { return slices.Contains(AllOutboxFrameTypes, v) }

// OutboxAcceptedMode indicates whether an outbox batch updated active state or late history.
type OutboxAcceptedMode string

const (
	OutboxModeActive      OutboxAcceptedMode = "active"
	OutboxModeLateHistory OutboxAcceptedMode = "late_history"
)

var AllOutboxAcceptedModes = []OutboxAcceptedMode{
	OutboxModeActive,
	OutboxModeLateHistory,
}

// FollowupMode selects how follow-up instructions interact with an active attempt.
type FollowupMode string

const (
	FollowupModeQueue          FollowupMode = "queue"
	FollowupModeInject         FollowupMode = "inject"
	FollowupModeSteer          FollowupMode = "steer"
	FollowupModeForkNewSession FollowupMode = "fork_new_session"
)

var AllFollowupModes = []FollowupMode{
	FollowupModeQueue,
	FollowupModeInject,
	FollowupModeSteer,
	FollowupModeForkNewSession,
}

func (v FollowupMode) IsValid() bool { return slices.Contains(AllFollowupModes, v) }

// PendingInputSource identifies the origin of a queued pending input.
type PendingInputSource string

const (
	PendingSourceHuman      PendingInputSource = "human"
	PendingSourceDiffDrawer PendingInputSource = "diff_drawer"
	PendingSourceRyugi      PendingInputSource = "ryugi"
	PendingSourcePA         PendingInputSource = "pa"
	PendingSourceAgent      PendingInputSource = "agent"
	PendingSourceSystem     PendingInputSource = "system"
)

var AllPendingInputSources = []PendingInputSource{
	PendingSourceHuman,
	PendingSourceDiffDrawer,
	PendingSourceRyugi,
	PendingSourcePA,
	PendingSourceAgent,
	PendingSourceSystem,
}

func (v PendingInputSource) IsValid() bool { return slices.Contains(AllPendingInputSources, v) }

// TaskSourceKind classifies context items attached to a session's Sources card.
type TaskSourceKind string

const (
	TaskSourceFile TaskSourceKind = "file"
	TaskSourceLink TaskSourceKind = "link"
	TaskSourceNmem TaskSourceKind = "nmem" // Read-only historical rows.
	TaskSourceH8S  TaskSourceKind = "h8s"
	TaskSourceH8C  TaskSourceKind = "h8c"
)

var AllTaskSourceKinds = []TaskSourceKind{
	TaskSourceFile,
	TaskSourceLink,
	TaskSourceNmem,
	TaskSourceH8S,
	TaskSourceH8C,
}

func (v TaskSourceKind) IsValid() bool { return slices.Contains(AllTaskSourceKinds, v) }

// BoardMemberState tracks a swarm or cross-machine worker's live state.
type BoardMemberState string

const (
	BoardMemberWorking BoardMemberState = "working"
	BoardMemberWaiting BoardMemberState = "waiting"
	BoardMemberStopped BoardMemberState = "stopped"
	BoardMemberKilled  BoardMemberState = "killed"
)

var AllBoardMemberStates = []BoardMemberState{
	BoardMemberWorking,
	BoardMemberWaiting,
	BoardMemberStopped,
	BoardMemberKilled,
}

func (v BoardMemberState) IsValid() bool { return slices.Contains(AllBoardMemberStates, v) }

// PAThreadStatus tracks PA conversation lifecycle.
type PAThreadStatus string

const (
	PAThreadActive   PAThreadStatus = "active"
	PAThreadArchived PAThreadStatus = "archived"
)

var AllPAThreadStatuses = []PAThreadStatus{
	PAThreadActive,
	PAThreadArchived,
}

func (v PAThreadStatus) IsValid() bool { return slices.Contains(AllPAThreadStatuses, v) }

// PAMessageRole identifies speaker roles in PA threads.
type PAMessageRole string

const (
	PARoleUser      PAMessageRole = "user"
	PARoleAssistant PAMessageRole = "assistant"
	PARoleSystem    PAMessageRole = "system"
)

var AllPAMessageRoles = []PAMessageRole{
	PARoleUser,
	PARoleAssistant,
	PARoleSystem,
}

func (v PAMessageRole) IsValid() bool { return slices.Contains(AllPAMessageRoles, v) }

// AgentState describes the probed readiness of one ACP agent adapter on a machine.
type AgentState string

const (
	AgentStateReady         AgentState = "ready"
	AgentStateNeedsLogin    AgentState = "needs_login"
	AgentStateMissingBridge AgentState = "missing_bridge"
	AgentStateNotInstalled  AgentState = "not_installed"
	AgentStateError         AgentState = "error"
	AgentStateDisabled      AgentState = "disabled"
	AgentStateChecking      AgentState = "checking"
	AgentStateInstalling    AgentState = "installing"
)

var AllAgentStates = []AgentState{
	AgentStateReady,
	AgentStateNeedsLogin,
	AgentStateMissingBridge,
	AgentStateNotInstalled,
	AgentStateError,
	AgentStateDisabled,
	AgentStateChecking,
	AgentStateInstalling,
}

func (v AgentState) IsValid() bool { return slices.Contains(AllAgentStates, v) }

// PairingScope defines which credentials a one-time pairing code is allowed to issue.
type PairingScope string

const (
	PairingScopeRunner PairingScope = "runner"
	PairingScopeClient PairingScope = "client"
	PairingScopeBoth   PairingScope = "both"
)

var AllPairingScopes = []PairingScope{
	PairingScopeRunner,
	PairingScopeClient,
	PairingScopeBoth,
}

func (v PairingScope) IsValid() bool { return slices.Contains(AllPairingScopes, v) }

// PairingCodeState tracks the lifecycle of a one-time pairing code.
type PairingCodeState string

const (
	PairingCodePending PairingCodeState = "pending"
	PairingCodeClaimed PairingCodeState = "claimed"
	PairingCodeExpired PairingCodeState = "expired"
	PairingCodeRevoked PairingCodeState = "revoked"
)

var AllPairingCodeStates = []PairingCodeState{
	PairingCodePending,
	PairingCodeClaimed,
	PairingCodeExpired,
	PairingCodeRevoked,
}

func (v PairingCodeState) IsValid() bool { return slices.Contains(AllPairingCodeStates, v) }

// MachineSource distinguishes static YAML-managed machines from dynamically paired machines.
type MachineSource string

const (
	MachineSourceYAML   MachineSource = "yaml"
	MachineSourcePaired MachineSource = "paired"
)

var AllMachineSources = []MachineSource{
	MachineSourceYAML,
	MachineSourcePaired,
}

func (v MachineSource) IsValid() bool { return slices.Contains(AllMachineSources, v) }

// ProjectSource distinguishes static YAML-managed projects from UI/API-registered projects.
type ProjectSource string

const (
	ProjectSourceYAML ProjectSource = "yaml"
	ProjectSourceUI   ProjectSource = "ui"
)

var AllProjectSources = []ProjectSource{
	ProjectSourceYAML,
	ProjectSourceUI,
}

func (v ProjectSource) IsValid() bool { return slices.Contains(AllProjectSources, v) }

// HubHostMode describes whether the primary Hub also hosts a registered local Runner.
type HubHostMode string

const (
	HubHostModePureHub   HubHostMode = "pure_hub"
	HubHostModeHubRunner HubHostMode = "hub_runner"
)

var AllHubHostModes = []HubHostMode{HubHostModePureHub, HubHostModeHubRunner}

func (v HubHostMode) IsValid() bool { return slices.Contains(AllHubHostModes, v) }

// MachineRole distinguishes full peer nodes (can take primary controller duty) from restricted workers (e.g. VPS).
type MachineRole string

const (
	MachineRoleFull   MachineRole = "full"
	MachineRoleWorker MachineRole = "worker"
)

var AllMachineRoles = []MachineRole{
	MachineRoleFull,
	MachineRoleWorker,
}

func (v MachineRole) IsValid() bool { return slices.Contains(AllMachineRoles, v) }

// ProjectPartKind distinguishes Git repositories from plain folders inside a Project.
type ProjectPartKind string

const (
	ProjectPartGit    ProjectPartKind = "git"
	ProjectPartFolder ProjectPartKind = "folder"
)

var AllProjectPartKinds = []ProjectPartKind{
	ProjectPartGit,
	ProjectPartFolder,
}

func (v ProjectPartKind) IsValid() bool { return slices.Contains(AllProjectPartKinds, v) }

// LocationIsolation controls whether tasks run in a Git worktree or directly in-place.
type LocationIsolation string

const (
	IsolationWorktree LocationIsolation = "worktree"
	IsolationInPlace  LocationIsolation = "in_place"
)

var AllLocationIsolations = []LocationIsolation{
	IsolationWorktree,
	IsolationInPlace,
}

func (v LocationIsolation) IsValid() bool { return slices.Contains(AllLocationIsolations, v) }

// Runner control-plane capability flags negotiated in runner.hello / hub.welcome.
const (
	RunnerCapAgentsV1     = "agents.v1"
	RunnerCapFSV1         = "fs.v1"
	RunnerCapBundleV1     = "bundle.v1"
	RunnerCapFSPlainV1    = "fs.plain.v1"
	RunnerCapQuotasV1     = "quotas.v1"
	RunnerCapAgentAuthV1  = "agent_auth.v1"
	RunnerCapLeaseV2      = "lease.v2"
	RunnerCapInjectV1     = "inject.v1"
	RunnerCapAppBundle    = "app_bundle"
	RunnerCapMCPCatalogV1 = "mcp_catalog_v1"
)

// PinnedBridgePackages defines the exact whitelisted npm baseline packages installed into <dataDir>/acp-adapters.
var PinnedBridgePackages = map[Adapter]string{
	AdapterClaude:   "@agentclientprotocol/claude-agent-acp@0.112.0",
	AdapterCodex:    "@agentclientprotocol/codex-acp@2.16.0",
	AdapterOpenCode: "opencode-ai@1.19.6",
	AdapterPi:       "@wenzewoo/pi-acp@0.3.6",
}

// IsActiveAttemptState reports whether st holds task/session exclusivity.
func IsActiveAttemptState(st AttemptState) bool {
	return slices.Contains(ActiveAttemptStates, st)
}

// WorkspacePresenceStatus tracks the retained global owner presence state.
type WorkspacePresenceStatus string

const (
	WorkspacePresenceOnline   WorkspacePresenceStatus = "online"
	WorkspacePresenceSleeping WorkspacePresenceStatus = "sleeping"
	WorkspacePresenceAway     WorkspacePresenceStatus = "away"
	WorkspacePresenceFocus    WorkspacePresenceStatus = "focus"
)

var AllWorkspacePresenceStatuses = []WorkspacePresenceStatus{
	WorkspacePresenceOnline,
	WorkspacePresenceSleeping,
	WorkspacePresenceAway,
	WorkspacePresenceFocus,
}

func (v WorkspacePresenceStatus) IsValid() bool {
	return slices.Contains(AllWorkspacePresenceStatuses, v)
}

// VoiceProviderMode selects how audio dictation is transcribed.
type VoiceProviderMode string

const (
	VoiceProviderNative   VoiceProviderMode = "native"
	VoiceProviderExternal VoiceProviderMode = "external"
)

var AllVoiceProviderModes = []VoiceProviderMode{
	VoiceProviderNative,
	VoiceProviderExternal,
}

func (v VoiceProviderMode) IsValid() bool {
	return slices.Contains(AllVoiceProviderModes, v)
}

// AttemptReplyKind summarizes a terminal attempt's visible reply kind for Frame-1 timeline layout.
type AttemptReplyKind string

const (
	AttemptReplyNone   AttemptReplyKind = "none"
	AttemptReplyBusSay AttemptReplyKind = "bus_say"
	AttemptReplyProse  AttemptReplyKind = "prose"
)

var AllAttemptReplyKinds = []AttemptReplyKind{
	AttemptReplyNone,
	AttemptReplyBusSay,
	AttemptReplyProse,
}

func (v AttemptReplyKind) IsValid() bool {
	return slices.Contains(AllAttemptReplyKinds, v)
}

const (
	MaxTaskTagCount = 16
	MaxTaskTagRunes = 48
)

// NormalizeTaskTags trims, bounds (<=48 runes), deduplicates (case-insensitively),
// and caps task tags at 16 entries.
func NormalizeTaskTags(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		t := strings.TrimSpace(item)
		if t == "" {
			continue
		}
		if runes := []rune(t); len(runes) > MaxTaskTagRunes {
			t = string(runes[:MaxTaskTagRunes])
		}
		key := strings.ToLower(t)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, t)
		if len(out) >= MaxTaskTagCount {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SQLInClause formats a typed string enum slice as a SQL IN list: 'a', 'b', 'c'.
func SQLInClause[T ~string](values []T) string {
	parts := make([]string, len(values))
	for i, v := range values {
		escaped := strings.ReplaceAll(string(v), "'", "''")
		parts[i] = "'" + escaped + "'"
	}
	return strings.Join(parts, ", ")
}
