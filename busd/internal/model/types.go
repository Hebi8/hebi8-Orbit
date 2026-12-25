package model

import (
	"encoding/json"
	"strings"
)

// Enum values matching docs/active/architecture/session-bus-daemon.md.
const (
	HostKindOrbit      = "orbit"
	HostKindHebi8      = "hebi8"
	HostKindStandalone = "standalone"

	PresenceIdle     = "idle"
	PresenceRunning  = "running"
	PresenceDetached = "detached"

	LifecycleActive    = "active"
	LifecycleArchived  = "archived"
	LifecycleCancelled = "cancelled"

	WakePolicyAuto       = "auto"
	WakePolicyUrgentOnly = "urgent_only"
	WakePolicyPassive    = "passive"

	PriorityNormal = "normal"
	PriorityUrgent = "urgent"

	MessageStateUnread  = "unread"
	MessageStateRead    = "read"
	MessageStateExpired = "expired"

	TopicKindRSS     = "rss"
	TopicKindBoard   = "board"
	TopicKindWebhook = "webhook"
	TopicKindTimer   = "timer"
	TopicKindCustom  = "custom"

	SeverityInfo      = "info"
	SeverityImportant = "important"
	SeverityUrgent    = "urgent"

	WakeModeNever  = "never"
	WakeModeMatch  = "match"
	WakeModeAlways = "always"

	TargetKindDirect = "direct"
	TargetKindTopic  = "topic"

	RuleKindOnce     = "once"
	RuleKindInterval = "interval"
	RuleKindCron     = "cron"

	ScheduleStateActive    = "active"
	ScheduleStateCompleted = "completed"
	ScheduleStateCancelled = "cancelled"

	WakeReasonDirectMessage = "direct_message"
	WakeReasonTurnEndUnread = "turn_end_unread"
	WakeReasonTimer         = "timer"
	WakeReasonFeedAlert     = "feed_alert"

	WakeStatePending = "pending"
	WakeStateLeased  = "leased"
	WakeStateAcked   = "acked"
	WakeStateSkipped = "skipped"
	WakeStateFailed  = "failed"

	DefaultDebounceMs       int64 = 1200
	MaxCoalesceWindowMs     int64 = 5000
	DefaultRemindCooldownMs int64 = 15000
	DefaultRSSPollSec       int   = 900
	MinRSSPollSec           int   = 60
	DefaultLeaseMs          int64 = 30000
	MaxClaimWaitMs          int64 = 30000
	MaxBackoffMs            int64 = 60000
	MaxWakeAttempts         int   = 5
)

// Mailbox represents a session or actor endpoint on the bus.
type Mailbox struct {
	MailboxID        string `json:"mailbox_id"`
	Title            string `json:"title"`
	HostKind         string `json:"host_kind"`
	HostID           string `json:"host_id"`
	MachineID        string `json:"machine_id"`
	Presence         string `json:"presence"`
	Lifecycle        string `json:"lifecycle"`
	WakePolicy       string `json:"wake_policy"`
	DebounceMs       int64  `json:"debounce_ms"`
	RemindCooldownMs int64  `json:"remind_cooldown_ms"`
	LastRemindedAt   int64  `json:"last_reminded_at"`
	CreatedAt        int64  `json:"created_at"`
	UpdatedAt        int64  `json:"updated_at"`
	ClosedAt         *int64 `json:"closed_at,omitempty"`
	UnreadDirect     *int   `json:"unread_direct,omitempty"`
}

// DirectMessage is a point-to-point message delivered to a mailbox.
type DirectMessage struct {
	MsgSeq         int64           `json:"msg_seq"`
	MsgID          string          `json:"msg_id"`
	ToMailboxID    string          `json:"to_mailbox_id"`
	FromMailboxID  string          `json:"from_mailbox_id"`
	ReplyToMsgID   string          `json:"reply_to_msg_id,omitempty"`
	Priority       string          `json:"priority"`
	Body           string          `json:"body"`
	Meta           json.RawMessage `json:"meta,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	State          string          `json:"state"`
	NotifiedCount  int             `json:"notified_count"`
	LastNotifiedAt int64           `json:"last_notified_at"`
	CreatedAt      int64           `json:"created_at"`
	ReadAt         *int64          `json:"read_at,omitempty"`
}

// Topic is an ambient feed channel (RSS, board, webhook, timer, or custom).
type Topic struct {
	TopicID     string `json:"topic_id"`
	Kind        string `json:"kind"`
	Title       string `json:"title"`
	Description string `json:"description"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
}

// FeedItem is a deduplicated item published to a topic.
type FeedItem struct {
	ItemSeq     int64           `json:"item_seq"`
	ItemID      string          `json:"item_id"`
	TopicID     string          `json:"topic_id"`
	DedupKey    string          `json:"dedup_key"`
	Title       string          `json:"title"`
	Summary     string          `json:"summary"`
	URL         string          `json:"url,omitempty"`
	Severity    string          `json:"severity"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	PublishedAt int64           `json:"published_at"`
	CreatedAt   int64           `json:"created_at"`
}

// Subscription binds a mailbox to a topic with an incremental cursor and wake rules.
type Subscription struct {
	MailboxID  string `json:"mailbox_id"`
	TopicID    string `json:"topic_id"`
	TopicKind  string `json:"topic_kind,omitempty"`
	TopicTitle string `json:"topic_title,omitempty"`
	CursorSeq  int64  `json:"cursor_seq"`
	WakeMode   string `json:"wake_mode"`
	WakeFilter string `json:"wake_filter"`
	Active     bool   `json:"active"`
	Unread     int    `json:"unread,omitempty"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`
}

// Schedule represents a one-shot, interval, or cron scheduled delivery.
type Schedule struct {
	ScheduleID     string          `json:"schedule_id"`
	OwnerMailboxID string          `json:"owner_mailbox_id,omitempty"`
	TargetKind     string          `json:"target_kind"`
	TargetID       string          `json:"target_id"`
	RuleKind       string          `json:"rule_kind"`
	RunAtMs        *int64          `json:"run_at_ms,omitempty"`
	IntervalSec    *int            `json:"interval_sec,omitempty"`
	CronExpr       string          `json:"cron_expr,omitempty"`
	Timezone       string          `json:"timezone"`
	Priority       string          `json:"priority"`
	Title          string          `json:"title,omitempty"`
	Body           string          `json:"body"`
	Meta           json.RawMessage `json:"meta,omitempty"`
	MaxRuns        int             `json:"max_runs"`
	RunCount       int             `json:"run_count"`
	LastRunAt      *int64          `json:"last_run_at,omitempty"`
	NextRunAt      *int64          `json:"next_run_at,omitempty"`
	State          string          `json:"state"`
	CreatedAt      int64           `json:"created_at"`
	UpdatedAt      int64           `json:"updated_at"`
}

// RSSSource defines a polled RSS 2.0 or Atom 1.0 feed source.
type RSSSource struct {
	SourceID            string `json:"source_id"`
	TopicID             string `json:"topic_id"`
	FeedURL             string `json:"feed_url"`
	Title               string `json:"title"`
	PollIntervalSec     int    `json:"poll_interval_sec"`
	ETag                string `json:"etag,omitempty"`
	LastModified        string `json:"last_modified,omitempty"`
	LastPolledAt        int64  `json:"last_polled_at"`
	NextPollAt          int64  `json:"next_poll_at"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	LastError           string `json:"last_error,omitempty"`
	Enabled             bool   `json:"enabled"`
	CreatedAt           int64  `json:"created_at"`
	UpdatedAt           int64  `json:"updated_at"`
}

// WakeTicket is an outbound-claimable wakeup lease for a host.
type WakeTicket struct {
	TicketSeq     int64    `json:"ticket_seq"`
	TicketID      string   `json:"ticket_id"`
	HostID        string   `json:"host_id"`
	MailboxID     string   `json:"mailbox_id"`
	Reason        string   `json:"reason"`
	Priority      string   `json:"priority"`
	Summary       string   `json:"summary"`
	MsgIDs        []string `json:"msg_ids"`
	FeedSeqs      []int64  `json:"feed_seqs"`
	State         string   `json:"state"`
	LeaseOwner    string   `json:"lease_owner,omitempty"`
	LeaseUntilMs  int64    `json:"lease_until_ms,omitempty"`
	LeaseSeq      int64    `json:"lease_seq"`
	Attempts      int      `json:"attempts"`
	AvailableAtMs int64    `json:"available_at_ms"`
	LastError     string   `json:"last_error,omitempty"`
	CreatedAt     int64    `json:"created_at"`
	UpdatedAt     int64    `json:"updated_at"`
}

// --- API Request / Response DTOs ---

type UpsertMailboxRequest struct {
	MailboxID        string  `json:"mailbox_id"`
	Title            *string `json:"title,omitempty"`
	HostKind         *string `json:"host_kind,omitempty"`
	HostID           *string `json:"host_id,omitempty"`
	MachineID        *string `json:"machine_id,omitempty"`
	Presence         *string `json:"presence,omitempty"`
	Lifecycle        *string `json:"lifecycle,omitempty"`
	WakePolicy       *string `json:"wake_policy,omitempty"`
	DebounceMs       *int64  `json:"debounce_ms,omitempty"`
	RemindCooldownMs *int64  `json:"remind_cooldown_ms,omitempty"`
}

type UpsertMailboxResponse struct {
	Mailbox            Mailbox `json:"mailbox"`
	CancelledSchedules int     `json:"cancelled_schedules,omitempty"`
	DeactivatedSubs    int     `json:"deactivated_subscriptions,omitempty"`
	SkippedTickets     int     `json:"skipped_tickets,omitempty"`
}

type UpdatePresenceRequest struct {
	MailboxID string `json:"mailbox_id"`
	Presence  string `json:"presence"`
}

type UpdatePresenceResponse struct {
	Mailbox    Mailbox     `json:"mailbox"`
	WakeTicket *WakeTicket `json:"wake_ticket,omitempty"`
}

type SayRequest struct {
	ToMailboxID    string          `json:"to_mailbox_id"`
	FromMailboxID  string          `json:"from_mailbox_id"`
	ReplyToMsgID   string          `json:"reply_to_msg_id,omitempty"`
	Priority       string          `json:"priority,omitempty"`
	Body           string          `json:"body"`
	Meta           json.RawMessage `json:"meta,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	NoWake         bool            `json:"no_wake,omitempty"`
}

type SayResponse struct {
	Message      DirectMessage `json:"message"`
	Deduplicated bool          `json:"deduplicated"`
	WakeTicketID string        `json:"wake_ticket_id,omitempty"`
}

type ReadMessagesRequest struct {
	HoldPending bool   `json:"hold_pending,omitempty"`
	MailboxID   string `json:"mailbox_id"`
	Limit       int    `json:"limit,omitempty"`
	IncludeRead bool   `json:"include_read,omitempty"`
	Peek        bool   `json:"peek,omitempty"`
	AfterSeq    int64  `json:"after_seq,omitempty"`
	MsgID       string `json:"msg_id,omitempty"`
}

type ReadMessagesResponse struct {
	Messages        []DirectMessage `json:"messages"`
	MarkedRead      int             `json:"marked_read"`
	MarkedReadIDs   []string        `json:"marked_read_ids,omitempty"`
	SkippedTickets  int             `json:"skipped_tickets"`
	RemainingUnread int             `json:"remaining_unread"`
}

type AckMessagesRequest struct {
	MailboxID       string   `json:"mailbox_id"`
	MsgIDs          []string `json:"msg_ids,omitempty"`
	IdempotencyKeys []string `json:"idempotency_keys,omitempty"`
	SuppressWake    bool     `json:"suppress_wake,omitempty"`
}

type AckMessagesResponse struct {
	MarkedRead     int `json:"marked_read"`
	SkippedTickets int `json:"skipped_tickets"`
	Suppressed     int `json:"suppressed,omitempty"`
}

type HookCheckResponse struct {
	MailboxID      string `json:"mailbox_id"`
	UnreadCount    int    `json:"unread_count"`
	NewUnreadCount int    `json:"new_unread_count"`
	UrgentCount    int    `json:"urgent_count"`
	ShouldRemind   bool   `json:"should_remind"`
	LatestFrom     string `json:"latest_from,omitempty"`
	LatestPreview  string `json:"latest_preview,omitempty"`
	Reminder       string `json:"reminder,omitempty"`
}

type PullNewsRequest struct {
	MailboxID string `json:"mailbox_id"`
	TopicID   string `json:"topic_id,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	Peek      bool   `json:"peek,omitempty"`
}

type PullNewsResponse struct {
	Items   []FeedItem       `json:"items"`
	Cursors map[string]int64 `json:"cursors"`
}

type UpsertSubscriptionRequest struct {
	MailboxID        string `json:"mailbox_id"`
	TopicID          string `json:"topic_id"`
	TopicKind        string `json:"topic_kind,omitempty"`
	TopicTitle       string `json:"topic_title,omitempty"`
	TopicDescription string `json:"topic_description,omitempty"`
	WakeMode         string `json:"wake_mode,omitempty"`
	WakeFilter       string `json:"wake_filter,omitempty"`
	CursorSeq        *int64 `json:"cursor_seq,omitempty"`
	Active           *bool  `json:"active,omitempty"`
	CreateIfMissing  bool   `json:"create_if_missing,omitempty"`
}

type UpsertSubscriptionResponse struct {
	Subscription Subscription `json:"subscription"`
}

type DeleteSubscriptionRequest struct {
	MailboxID string `json:"mailbox_id"`
	TopicID   string `json:"topic_id"`
}

type ListSubscriptionsResponse struct {
	Subscriptions []Subscription `json:"subscriptions"`
}

// RecentFeedItem is a public feed summary independent of subscription cursors.
type RecentFeedItem struct {
	ItemSeq     int64  `json:"item_seq"`
	TopicID     string `json:"topic_id"`
	Severity    string `json:"severity"`
	Title       string `json:"title"`
	PublishedAt int64  `json:"published_at"`
	DedupKey    string `json:"dedup_key"`
}

type RecentFeedItemsResponse struct {
	Items []RecentFeedItem `json:"items"`
}

type IngestEventRequest struct {
	// Topic mode fields
	TopicID      string          `json:"topic_id,omitempty"`
	TopicKind    string          `json:"topic_kind,omitempty"`
	TopicTitle   string          `json:"topic_title,omitempty"`
	DedupKey     string          `json:"dedup_key,omitempty"`
	Title        string          `json:"title,omitempty"`
	Summary      string          `json:"summary,omitempty"`
	URL          string          `json:"url,omitempty"`
	Severity     string          `json:"severity,omitempty"`
	Payload      json.RawMessage `json:"payload,omitempty"`
	PublishedAt  int64           `json:"published_at,omitempty"`
	SuppressWake bool            `json:"suppress_wake,omitempty"`

	// Direct mode fields
	ToMailboxID    string          `json:"to_mailbox_id,omitempty"`
	FromMailboxID  string          `json:"from_mailbox_id,omitempty"`
	ReplyToMsgID   string          `json:"reply_to_msg_id,omitempty"`
	Priority       string          `json:"priority,omitempty"`
	Body           string          `json:"body,omitempty"`
	Meta           json.RawMessage `json:"meta,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
}

type IngestEventResponse struct {
	Kind          string         `json:"kind"` // "topic" or "direct"
	Deduplicated  bool           `json:"deduplicated"`
	FeedItem      *FeedItem      `json:"feed_item,omitempty"`
	DirectMessage *DirectMessage `json:"direct_message,omitempty"`
	WakeTicketIDs []string       `json:"wake_ticket_ids,omitempty"`
}

type UpsertRSSSourceRequest struct {
	SourceID           string `json:"source_id,omitempty"`
	FeedURL            string `json:"feed_url"`
	Title              string `json:"title,omitempty"`
	PollIntervalSec    int    `json:"poll_interval_sec,omitempty"`
	Enabled            *bool  `json:"enabled,omitempty"`
	SubscribeMailboxID string `json:"subscribe_mailbox_id,omitempty"`
	WakeMode           string `json:"wake_mode,omitempty"`
	WakeFilter         string `json:"wake_filter,omitempty"`
}

type UpsertRSSSourceResponse struct {
	Source       RSSSource     `json:"source"`
	Subscription *Subscription `json:"subscription,omitempty"`
}

type ListRSSSourcesResponse struct {
	Sources []RSSSource `json:"sources"`
}

type DeleteRSSSourceRequest struct {
	SourceID string `json:"source_id"`
}

type DeleteRSSSourceResponse struct {
	SourceID string `json:"source_id"`
	Deleted  bool   `json:"deleted"`
}

type PollRSSRequest struct {
	SourceID string `json:"source_id,omitempty"`
}

type RSSPollResult struct {
	SourceID      string `json:"source_id"`
	TopicID       string `json:"topic_id"`
	StatusCode    int    `json:"status_code,omitempty"`
	NotModified   bool   `json:"not_modified,omitempty"`
	FetchedItems  int    `json:"fetched_items"`
	InsertedItems int    `json:"inserted_items"`
	WakeTickets   int    `json:"wake_tickets"`
	Error         string `json:"error,omitempty"`
}

type PollRSSResponse struct {
	Results []RSSPollResult `json:"results"`
}

type CreateScheduleRequest struct {
	ScheduleID     string          `json:"schedule_id,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	OwnerMailboxID string          `json:"owner_mailbox_id,omitempty"`
	TargetKind     string          `json:"target_kind"`
	TargetID       string          `json:"target_id"`
	RuleKind       string          `json:"rule_kind"`
	DelaySec       *int            `json:"delay_sec,omitempty"`
	RunAtMs        *int64          `json:"run_at_ms,omitempty"`
	RunAt          string          `json:"run_at,omitempty"`
	IntervalSec    *int            `json:"interval_sec,omitempty"`
	CronExpr       string          `json:"cron_expr,omitempty"`
	Timezone       string          `json:"timezone,omitempty"`
	Priority       string          `json:"priority,omitempty"`
	Title          string          `json:"title,omitempty"`
	Body           string          `json:"body,omitempty"`
	Meta           json.RawMessage `json:"meta,omitempty"`
	MaxRuns        int             `json:"max_runs,omitempty"`
}

type CreateScheduleResponse struct {
	Schedule Schedule `json:"schedule"`
}

type ListSchedulesResponse struct {
	Schedules []Schedule `json:"schedules"`
}

type CancelScheduleRequest struct {
	ScheduleID     string `json:"schedule_id"`
	OwnerMailboxID string `json:"owner_mailbox_id,omitempty"`
}

type CancelScheduleResponse struct {
	Schedule Schedule `json:"schedule"`
}

type WakeTicketCounts struct {
	Pending int `json:"pending"`
	Leased  int `json:"leased"`
	Failed  int `json:"failed"`
}

type WakeBackplaneResponse struct {
	Tickets []WakeTicket     `json:"tickets"`
	Counts  WakeTicketCounts `json:"counts"`
}

type ClaimWakeRequest struct {
	HostID     string `json:"host_id"`
	LeaseOwner string `json:"lease_owner"`
	Limit      int    `json:"limit,omitempty"`
	LeaseMs    int64  `json:"lease_ms,omitempty"`
	WaitMs     int64  `json:"wait_ms,omitempty"`
}

type ClaimWakeResponse struct {
	Tickets []WakeTicket `json:"tickets"`
}

type InspectWakeRequest struct {
	TicketID   string `json:"ticket_id"`
	LeaseOwner string `json:"lease_owner,omitempty"`
	LeaseSeq   int64  `json:"lease_seq"`
}

type InspectWakeResponse struct {
	Ticket    WakeTicket      `json:"ticket"`
	Messages  []DirectMessage `json:"messages"`
	FeedItems []FeedItem      `json:"feed_items"`
}

type AckWakeRequest struct {
	TicketID         string   `json:"ticket_id"`
	LeaseOwner       string   `json:"lease_owner,omitempty"`
	LeaseSeq         int64    `json:"lease_seq"`
	ConsumeItems     bool     `json:"consume_items,omitempty"`
	ConsumedMsgIDs   []string `json:"consumed_msg_ids,omitempty"`
	ConsumedFeedSeqs []int64  `json:"consumed_feed_seqs,omitempty"`
	RequeueRemaining bool     `json:"requeue_remaining,omitempty"`
}

type AckWakeResponse struct {
	Ticket WakeTicket `json:"ticket"`
}

type NackWakeRequest struct {
	TicketID     string `json:"ticket_id"`
	LeaseOwner   string `json:"lease_owner,omitempty"`
	LeaseSeq     int64  `json:"lease_seq"`
	Error        string `json:"error,omitempty"`
	RetryAfterMs int64  `json:"retry_after_ms,omitempty"`
	DeferOnly    bool   `json:"defer_only,omitempty"`
}

type NackWakeResponse struct {
	Ticket WakeTicket `json:"ticket"`
}

type SnapshotRequest struct {
	DestPath string `json:"dest_path,omitempty"`
}

type SnapshotResponse struct {
	DestPath string `json:"dest_path"`
	Bytes    int64  `json:"bytes"`
}

type FenceRequest struct {
	Fenced bool `json:"fenced"`
}

type FenceResponse struct {
	Fenced bool `json:"fenced"`
}

type HealthResponse struct {
	Status     string `json:"status"`
	DBRW       string `json:"db_rw"`
	DBRO       string `json:"db_ro"`
	PID        int    `json:"pid,omitempty"`
	InstanceID string `json:"instance_id,omitempty"`
	Fenced     bool   `json:"fenced,omitempty"`
	Error      string `json:"error,omitempty"`
}

// Validation helpers.

func ValidHostKind(v string) bool {
	return v == HostKindOrbit || v == HostKindHebi8 || v == HostKindStandalone
}

func ValidPresence(v string) bool {
	return v == PresenceIdle || v == PresenceRunning || v == PresenceDetached
}

func ValidLifecycle(v string) bool {
	return v == LifecycleActive || v == LifecycleArchived || v == LifecycleCancelled
}

func ValidWakePolicy(v string) bool {
	return v == WakePolicyAuto || v == WakePolicyUrgentOnly || v == WakePolicyPassive
}

func ValidPriority(v string) bool {
	return v == PriorityNormal || v == PriorityUrgent
}

func ValidTopicKind(v string) bool {
	return v == TopicKindRSS || v == TopicKindBoard || v == TopicKindWebhook || v == TopicKindTimer || v == TopicKindCustom
}

func ValidSeverity(v string) bool {
	return v == SeverityInfo || v == SeverityImportant || v == SeverityUrgent
}

func ValidWakeMode(v string) bool {
	return v == WakeModeNever || v == WakeModeMatch || v == WakeModeAlways
}

func ValidTargetKind(v string) bool {
	return v == TargetKindDirect || v == TargetKindTopic
}

func ValidRuleKind(v string) bool {
	return v == RuleKindOnce || v == RuleKindInterval || v == RuleKindCron
}

func NormalizeJSONObject(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "{}"
	}
	return trimmed
}
