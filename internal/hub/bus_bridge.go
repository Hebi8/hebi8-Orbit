package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	busOrbitHostKind           = "orbit"
	busOrbitHostID             = "orbit-hub"
	busMaxResponseBytes        = 32 << 20
	busHealthWaitTimeout       = 5 * time.Second
	busStopGraceTimeout        = 3 * time.Second
	busClaimWaitMs             = int64(20000)
	busClaimLeaseMs            = int64(30000)
	maxAutoWakeHops            = 5
	maxWakeMessageInlineRunes  = 1600
	maxWakeTicketTotalRunes    = 8000
	maxSpawnGoalBytes          = 64 * 1024
	busPresenceTopicID         = "workspace:presence"
	busAnnouncementsTopicID    = "workspace:announcements"
	busAnnouncementsTopTopicID = "workspace:announcements:top"
	busHebi8InboxTopicID       = "hebi8:inbox"
)

var (
	errBusUnavailable = errors.New("session bus daemon is not enabled or unavailable")
)

// busAPIError wraps a non-2xx JSON error returned by h8o-busd.
type busAPIError struct {
	StatusCode int
	Message    string
}

func (e *busAPIError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("busd HTTP %d", e.StatusCode)
}

// --- Standalone h8o-busd REST DTOs (zero Go import coupling with busd/) ---

type busHealthResponse struct {
	Status     string `json:"status"`
	DBRW       string `json:"db_rw"`
	DBRO       string `json:"db_ro"`
	PID        int    `json:"pid,omitempty"`
	InstanceID string `json:"instance_id,omitempty"`
	Fenced     bool   `json:"fenced,omitempty"`
	Error      string `json:"error,omitempty"`
}

type busMailbox struct {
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

type busUpsertMailboxRequest struct {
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

type busUpsertMailboxResponse struct {
	Mailbox            busMailbox `json:"mailbox"`
	CancelledSchedules int        `json:"cancelled_schedules,omitempty"`
	DeactivatedSubs    int        `json:"deactivated_subscriptions,omitempty"`
	SkippedTickets     int        `json:"skipped_tickets,omitempty"`
}

type busUpdatePresenceRequest struct {
	MailboxID string `json:"mailbox_id"`
	Presence  string `json:"presence"`
}

type busDirectMessage struct {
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

type busSayRequest struct {
	ToMailboxID     string          `json:"to_mailbox_id"`
	FromMailboxID   string          `json:"from_mailbox_id"`
	ReplyToMsgID    string          `json:"reply_to_msg_id,omitempty"`
	Priority        string          `json:"priority,omitempty"`
	Body            string          `json:"body"`
	Meta            json.RawMessage `json:"meta,omitempty"`
	IdempotencyKey  string          `json:"idempotency_key,omitempty"`
	NoWake          bool            `json:"no_wake,omitempty"`
	SkipStandbyWake bool            `json:"-"`
}

// busMessageEnvelope is the authoritative, Hub-injected sender & causal metadata stored under meta_json.envelope.
type busMessageEnvelope struct {
	ProjectID        string   `json:"project_id,omitempty"`
	ProjectName      string   `json:"project_name,omitempty"`
	SenderTaskID     string   `json:"sender_task_id,omitempty"`
	SenderTitle      string   `json:"sender_title,omitempty"`
	SenderRole       string   `json:"sender_role,omitempty"`
	ParentTaskID     string   `json:"parent_task_id,omitempty"`
	Tier             string   `json:"tier"`
	Tags             []string `json:"tags,omitempty"`
	LatestDeliveryID string   `json:"latest_delivery_id,omitempty"`
	TraceID          string   `json:"trace_id"`
	AutoHopCount     int      `json:"auto_hop_count"`
}

type busSayResponse struct {
	Message      busDirectMessage `json:"message"`
	Deduplicated bool             `json:"deduplicated"`
	WakeTicketID string           `json:"wake_ticket_id,omitempty"`
}

type busReadMessagesRequest struct {
	HoldPending bool   `json:"hold_pending,omitempty"`
	MailboxID   string `json:"mailbox_id"`
	Limit       int    `json:"limit,omitempty"`
	IncludeRead bool   `json:"include_read,omitempty"`
	Peek        bool   `json:"peek,omitempty"`
	AfterSeq    int64  `json:"after_seq,omitempty"`
	MsgID       string `json:"msg_id,omitempty"`
}

type busReadMessagesResponse struct {
	Receipts        []protocol.BusInputReceipt `json:"input_receipts,omitempty"`
	Messages        []busDirectMessage         `json:"messages"`
	MarkedRead      int                        `json:"marked_read"`
	MarkedReadIDs   []string                   `json:"marked_read_ids,omitempty"`
	SkippedTickets  int                        `json:"skipped_tickets"`
	RemainingUnread int                        `json:"remaining_unread"`
	StandbyIgnored  bool                       `json:"standby_ignored,omitempty"`
	StandbyNote     string                     `json:"standby_note,omitempty"`
	UserRead        string                     `json:"user_read,omitempty"`
}

type busAckMessagesRequest struct {
	MailboxID       string   `json:"mailbox_id"`
	MsgIDs          []string `json:"msg_ids,omitempty"`
	IdempotencyKeys []string `json:"idempotency_keys,omitempty"`
	SuppressWake    bool     `json:"suppress_wake,omitempty"`
}

type busAckMessagesResponse struct {
	MarkedRead     int `json:"marked_read"`
	SkippedTickets int `json:"skipped_tickets"`
	Suppressed     int `json:"suppressed,omitempty"`
}

type busHookCheckResponse struct {
	MailboxID      string `json:"mailbox_id"`
	UnreadCount    int    `json:"unread_count"`
	NewUnreadCount int    `json:"new_unread_count"`
	UrgentCount    int    `json:"urgent_count"`
	ShouldRemind   bool   `json:"should_remind"`
	LatestFrom     string `json:"latest_from,omitempty"`
	LatestPreview  string `json:"latest_preview,omitempty"`
	Reminder       string `json:"reminder,omitempty"`
}

type busFeedItem struct {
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

type busPullNewsRequest struct {
	MailboxID string `json:"mailbox_id"`
	TopicID   string `json:"topic_id,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	Peek      bool   `json:"peek,omitempty"`
}

type busPullNewsResponse struct {
	Items   []busFeedItem    `json:"items"`
	Cursors map[string]int64 `json:"cursors"`
}

type busSubscription struct {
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

type busSubscriptionsResponse struct {
	Subscriptions []busSubscription `json:"subscriptions"`
}

type busUpsertSubscriptionRequest struct {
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

type busDeleteSubscriptionRequest struct {
	MailboxID string `json:"mailbox_id"`
	TopicID   string `json:"topic_id"`
}

type busIngestEventRequest struct {
	TopicID        string          `json:"topic_id,omitempty"`
	TopicKind      string          `json:"topic_kind,omitempty"`
	TopicTitle     string          `json:"topic_title,omitempty"`
	DedupKey       string          `json:"dedup_key,omitempty"`
	Title          string          `json:"title,omitempty"`
	Summary        string          `json:"summary,omitempty"`
	URL            string          `json:"url,omitempty"`
	Severity       string          `json:"severity,omitempty"`
	Payload        json.RawMessage `json:"payload,omitempty"`
	PublishedAt    int64           `json:"published_at,omitempty"`
	SuppressWake   bool            `json:"suppress_wake,omitempty"`
	ToMailboxID    string          `json:"to_mailbox_id,omitempty"`
	FromMailboxID  string          `json:"from_mailbox_id,omitempty"`
	ReplyToMsgID   string          `json:"reply_to_msg_id,omitempty"`
	Priority       string          `json:"priority,omitempty"`
	Body           string          `json:"body,omitempty"`
	Meta           json.RawMessage `json:"meta,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
}

type busUpsertRSSSourceRequest struct {
	SourceID           string `json:"source_id,omitempty"`
	FeedURL            string `json:"feed_url"`
	Title              string `json:"title,omitempty"`
	PollIntervalSec    int    `json:"poll_interval_sec,omitempty"`
	Enabled            *bool  `json:"enabled,omitempty"`
	SubscribeMailboxID string `json:"subscribe_mailbox_id,omitempty"`
	WakeMode           string `json:"wake_mode,omitempty"`
	WakeFilter         string `json:"wake_filter,omitempty"`
}

type busCreateScheduleRequest struct {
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

type busCancelScheduleRequest struct {
	ScheduleID     string `json:"schedule_id"`
	OwnerMailboxID string `json:"owner_mailbox_id,omitempty"`
}

type busWakeTicket struct {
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

type busClaimWakeRequest struct {
	HostID     string `json:"host_id"`
	LeaseOwner string `json:"lease_owner"`
	Limit      int    `json:"limit,omitempty"`
	LeaseMs    int64  `json:"lease_ms,omitempty"`
	WaitMs     int64  `json:"wait_ms,omitempty"`
}

type busClaimWakeResponse struct {
	Tickets []busWakeTicket `json:"tickets"`
}

type busInspectWakeRequest struct {
	TicketID   string `json:"ticket_id"`
	LeaseOwner string `json:"lease_owner,omitempty"`
	LeaseSeq   int64  `json:"lease_seq"`
}

type busInspectWakeResponse struct {
	Ticket    busWakeTicket      `json:"ticket"`
	Messages  []busDirectMessage `json:"messages"`
	FeedItems []busFeedItem      `json:"feed_items"`
}

type busAckWakeRequest struct {
	TicketID         string   `json:"ticket_id"`
	LeaseOwner       string   `json:"lease_owner,omitempty"`
	LeaseSeq         int64    `json:"lease_seq"`
	ConsumeItems     bool     `json:"consume_items,omitempty"`
	ConsumedMsgIDs   []string `json:"consumed_msg_ids,omitempty"`
	ConsumedFeedSeqs []int64  `json:"consumed_feed_seqs,omitempty"`
	RequeueRemaining bool     `json:"requeue_remaining,omitempty"`
}

type busNackWakeRequest struct {
	TicketID     string `json:"ticket_id"`
	LeaseOwner   string `json:"lease_owner,omitempty"`
	LeaseSeq     int64  `json:"lease_seq"`
	Error        string `json:"error,omitempty"`
	RetryAfterMs int64  `json:"retry_after_ms,omitempty"`
	DeferOnly    bool   `json:"defer_only,omitempty"`
}

type busNackWakeResponse struct {
	Ticket busWakeTicket `json:"ticket"`
}

type busFenceRequest struct {
	Fenced bool `json:"fenced"`
}

type busFenceResponse struct {
	Fenced bool `json:"fenced"`
}

type busSnapshotRequest struct {
	DestPath string `json:"dest_path,omitempty"`
}

type busSnapshotResponse struct {
	DestPath string `json:"dest_path"`
	Bytes    int64  `json:"bytes"`
}

// BusBridgeConfig configures Hub's sidecar hosting and HTTP/Unix client for h8o-busd.
type BusBridgeConfig struct {
	DataDir        string
	Executable     string
	BusBin         string
	BusSocketPath  string
	BusHTTPURL     string
	BusHTTPToken   string
	DisableAutoBus bool
}

// BusBridge manages the co-located h8o-busd daemon lifecycle (when auto-hosted),
// talks to h8o-busd over Unix socket or loopback HTTP REST, and runs Hub's WakeClaimLoop.
type BusBridge struct {
	server *Server
	cfg    BusBridgeConfig

	mu                sync.RWMutex
	started           bool
	stopped           bool
	enabled           bool
	configured        bool
	managed           bool
	socketPath        string
	baseURL           string
	token             string
	httpClient        *http.Client
	claimClient       *http.Client
	cmd               *exec.Cmd
	procDone          chan struct{}
	procPID           int
	pidFile           string
	instanceID        string
	lastBridgedBusSeq int64
	loopCancel        context.CancelFunc
	loopWG            sync.WaitGroup

	selfHealOnce sync.Once

	// Strict global lock hierarchy: taskMailboxLocks (1) -> taskSyncLocks (2) -> childReceiptLocks (3).
	// Callers holding childReceiptLocks MUST pass SkipStandbyWake: true to Say and call
	// WakeTaskStandbyAfterSay only after releasing childReceiptLocks.
	taskMailboxMu    sync.Mutex
	taskMailboxLocks map[string]*sync.Mutex

	taskSyncMu     sync.Mutex
	taskSyncLocks  map[string]*sync.Mutex
	dirtySyncMu    sync.Mutex
	dirtySyncTasks map[string]struct{}
	nextStartTryAt time.Time

	presenceRemindedMu        sync.Mutex
	presenceRemindedByAttempt map[string]int64
	presenceRemindedBySession map[string]int64
	attemptSessionKey         map[string]string
	pendingSessionPresence    map[string]stagedPresenceReminder
}

type stagedPresenceReminder struct {
	sessionKey string
	updatedAt  int64
}

func newBusBridge(s *Server, cfg BusBridgeConfig) *BusBridge {
	return &BusBridge{
		server:                    s,
		cfg:                       cfg,
		taskMailboxLocks:          map[string]*sync.Mutex{},
		taskSyncLocks:             map[string]*sync.Mutex{},
		dirtySyncTasks:            map[string]struct{}{},
		presenceRemindedByAttempt: map[string]int64{},
		presenceRemindedBySession: map[string]int64{},
		attemptSessionKey:         map[string]string{},
		pendingSessionPresence:    map[string]stagedPresenceReminder{},
	}
}

func sessionPresenceKey(wbSessionID, taskID string) string {
	if s := strings.TrimSpace(wbSessionID); s != "" {
		return "ses:" + s
	}
	if t := strings.TrimSpace(taskID); t != "" {
		return "task:" + t
	}
	return ""
}

func (b *BusBridge) hasSessionSeenPresence(wbSessionID, taskID string, updatedAt int64) bool {
	if b == nil {
		return false
	}
	key := sessionPresenceKey(wbSessionID, taskID)
	if key == "" {
		return false
	}
	watermark := updatedAt
	if watermark <= 0 {
		watermark = 1
	}
	b.presenceRemindedMu.Lock()
	defer b.presenceRemindedMu.Unlock()
	return b.presenceRemindedBySession[key] >= watermark
}

func (b *BusBridge) bindAttemptSession(attemptID, wbSessionID, taskID string) {
	if b == nil {
		return
	}
	attemptID = strings.TrimSpace(attemptID)
	key := sessionPresenceKey(wbSessionID, taskID)
	if attemptID == "" || key == "" {
		return
	}
	b.presenceRemindedMu.Lock()
	if b.attemptSessionKey == nil || len(b.attemptSessionKey) > 2048 {
		b.attemptSessionKey = map[string]string{}
	}
	b.attemptSessionKey[attemptID] = key
	b.presenceRemindedMu.Unlock()
}

func (b *BusBridge) stageAttemptPresenceReminder(wbSessionID, taskID, attemptID string, updatedAt int64) {
	if b == nil || updatedAt <= 0 {
		return
	}
	key := sessionPresenceKey(wbSessionID, taskID)
	attemptID = strings.TrimSpace(attemptID)
	b.presenceRemindedMu.Lock()
	if attemptID != "" {
		if b.presenceRemindedByAttempt == nil || len(b.presenceRemindedByAttempt) > 2048 {
			b.presenceRemindedByAttempt = map[string]int64{}
		}
		if updatedAt > b.presenceRemindedByAttempt[attemptID] {
			b.presenceRemindedByAttempt[attemptID] = updatedAt
		}
		if key != "" {
			if b.attemptSessionKey == nil || len(b.attemptSessionKey) > 2048 {
				b.attemptSessionKey = map[string]string{}
			}
			b.attemptSessionKey[attemptID] = key
			if b.pendingSessionPresence == nil || len(b.pendingSessionPresence) > 2048 {
				b.pendingSessionPresence = map[string]stagedPresenceReminder{}
			}
			b.pendingSessionPresence[attemptID] = stagedPresenceReminder{
				sessionKey: key,
				updatedAt:  updatedAt,
			}
		}
	}
	b.presenceRemindedMu.Unlock()
}

func (b *BusBridge) confirmSessionPresenceReminded(attemptID string) {
	if b == nil {
		return
	}
	attemptID = strings.TrimSpace(attemptID)
	if attemptID == "" {
		return
	}
	b.presenceRemindedMu.Lock()
	staged, ok := b.pendingSessionPresence[attemptID]
	if ok {
		delete(b.pendingSessionPresence, attemptID)
		if staged.sessionKey != "" && staged.updatedAt > 0 {
			if b.presenceRemindedBySession == nil || len(b.presenceRemindedBySession) > 2048 {
				b.presenceRemindedBySession = map[string]int64{}
			}
			if staged.updatedAt > b.presenceRemindedBySession[staged.sessionKey] {
				b.presenceRemindedBySession[staged.sessionKey] = staged.updatedAt
			}
		}
	}
	b.presenceRemindedMu.Unlock()
}

func (b *BusBridge) discardStagedPresenceReminder(attemptID string) {
	if b == nil {
		return
	}
	attemptID = strings.TrimSpace(attemptID)
	if attemptID == "" {
		return
	}
	b.presenceRemindedMu.Lock()
	delete(b.pendingSessionPresence, attemptID)
	b.presenceRemindedMu.Unlock()
}

func (b *BusBridge) markSessionPresenceReminded(wbSessionID, taskID, attemptID string, updatedAt int64) {
	if b == nil || updatedAt <= 0 {
		return
	}
	key := sessionPresenceKey(wbSessionID, taskID)
	attemptID = strings.TrimSpace(attemptID)
	b.presenceRemindedMu.Lock()
	if key != "" {
		if b.presenceRemindedBySession == nil || len(b.presenceRemindedBySession) > 2048 {
			b.presenceRemindedBySession = map[string]int64{}
		}
		if updatedAt > b.presenceRemindedBySession[key] {
			b.presenceRemindedBySession[key] = updatedAt
		}
		if attemptID != "" {
			if b.attemptSessionKey == nil || len(b.attemptSessionKey) > 2048 {
				b.attemptSessionKey = map[string]string{}
			}
			b.attemptSessionKey[attemptID] = key
		}
	}
	if attemptID != "" {
		if b.presenceRemindedByAttempt == nil || len(b.presenceRemindedByAttempt) > 2048 {
			b.presenceRemindedByAttempt = map[string]int64{}
		}
		if updatedAt > b.presenceRemindedByAttempt[attemptID] {
			b.presenceRemindedByAttempt[attemptID] = updatedAt
		}
	}
	b.presenceRemindedMu.Unlock()
}

func (b *BusBridge) claimPresenceReminder(attemptID string, p protocol.WorkspacePresence) (string, bool) {
	if b == nil || p.Status == "" || p.Status == protocol.WorkspacePresenceOnline {
		return "", false
	}
	line := formatWorkspacePresenceLine(p)
	if line == "" {
		return "", false
	}
	attemptID = strings.TrimSpace(attemptID)
	if attemptID == "" {
		return "", false
	}
	b.presenceRemindedMu.Lock()
	defer b.presenceRemindedMu.Unlock()
	if b.presenceRemindedByAttempt == nil {
		b.presenceRemindedByAttempt = map[string]int64{}
	}
	if prev := b.presenceRemindedByAttempt[attemptID]; prev >= p.UpdatedAt && p.UpdatedAt > 0 {
		return "", false
	}
	if len(b.presenceRemindedByAttempt) > 2048 {
		b.presenceRemindedByAttempt = map[string]int64{}
	}
	watermark := p.UpdatedAt
	if watermark <= 0 {
		watermark = 1
	}
	b.presenceRemindedByAttempt[attemptID] = watermark
	if key := b.attemptSessionKey[attemptID]; key != "" {
		if b.presenceRemindedBySession == nil || len(b.presenceRemindedBySession) > 2048 {
			b.presenceRemindedBySession = map[string]int64{}
		}
		if watermark > b.presenceRemindedBySession[key] {
			b.presenceRemindedBySession[key] = watermark
		}
	}
	return line, true
}

// Enabled reports whether the Hub currently has an active h8o-busd connection.
func (b *BusBridge) Enabled() bool {
	if b == nil {
		return false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.enabled && !b.stopped
}

// Configured reports whether h8o-busd is configured for this Hub (independently of transient readiness
// or shutdown state), returning false ONLY when --disable-bus is set or in unit tests with no busd binary/endpoint.
func (b *BusBridge) Configured() bool {
	if b == nil {
		return false
	}
	b.mu.RLock()
	configured := b.configured || b.enabled
	b.mu.RUnlock()
	if configured {
		return true
	}
	if strings.TrimSpace(b.cfg.BusSocketPath) != "" || strings.TrimSpace(b.cfg.BusHTTPURL) != "" {
		return true
	}
	if b.cfg.DisableAutoBus {
		return false
	}
	binPath, _ := b.resolveBusBinary()
	if binPath == "" {
		return false
	}
	fi, err := os.Stat(binPath)
	return err == nil && !fi.IsDir()
}

// Status returns diagnostic state for GET /api/v1/bus/status.
func (b *BusBridge) Status(ctx context.Context) map[string]any {
	if b == nil {
		return map[string]any{"enabled": false}
	}
	b.mu.RLock()
	enabled := b.enabled && !b.stopped
	managed := b.managed
	sock := b.socketPath
	httpURL := ""
	if sock == "" {
		httpURL = b.baseURL
	}
	pid := b.procPID
	b.mu.RUnlock()

	out := map[string]any{
		"enabled": enabled,
		"managed": managed,
		"host_id": busOrbitHostID,
	}
	if sock != "" {
		out["socket_path"] = sock
	}
	if httpURL != "" {
		out["http_url"] = httpURL
	}
	if pid > 0 {
		out["pid"] = pid
	}
	if enabled {
		h, err := b.Healthz(ctx)
		if err != nil {
			out["healthy"] = false
			out["error"] = err.Error()
		} else {
			out["healthy"] = h.Status == "ok"
			out["health"] = h
		}
	}
	return out
}

func (b *BusBridge) doRawJSONWithClient(ctx context.Context, cli *http.Client, method, endpoint string, reqBody any) (int, []byte, error) {
	b.mu.RLock()
	baseURL := b.baseURL
	token := b.token
	if cli == nil {
		cli = b.httpClient
	}
	b.mu.RUnlock()
	if cli == nil || baseURL == "" {
		return http.StatusServiceUnavailable, nil, errBusUnavailable
	}

	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return http.StatusBadRequest, nil, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+endpoint, bodyReader)
	if err != nil {
		return http.StatusInternalServerError, nil, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := cli.Do(req)
	if err != nil {
		return http.StatusBadGateway, nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, busMaxResponseBytes))
	if err != nil {
		return http.StatusBadGateway, nil, err
	}
	return resp.StatusCode, data, nil
}

func (b *BusBridge) doJSON(ctx context.Context, cli *http.Client, method, endpoint string, reqBody any, out any) error {
	status, data, err := b.doRawJSONWithClient(ctx, cli, method, endpoint, reqBody)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		var errPayload struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &errPayload)
		msg := strings.TrimSpace(errPayload.Error)
		if msg == "" {
			msg = strings.TrimSpace(string(data))
		}
		return &busAPIError{StatusCode: status, Message: msg}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode busd response %s: %w", endpoint, err)
		}
	}
	return nil
}

func (b *BusBridge) doRawJSON(ctx context.Context, method, endpoint string, reqBody any) (int, []byte, error) {
	return b.doRawJSONWithClient(ctx, nil, method, endpoint, reqBody)
}

// --- Typed busd Client Calls ---

func (b *BusBridge) Healthz(ctx context.Context) (busHealthResponse, error) {
	var resp busHealthResponse
	err := b.doJSON(ctx, nil, http.MethodGet, "/v1/healthz", nil, &resp)
	return resp, err
}

func (b *BusBridge) UpsertMailbox(ctx context.Context, req busUpsertMailboxRequest) (busUpsertMailboxResponse, error) {
	var resp busUpsertMailboxResponse
	err := b.doJSON(ctx, nil, http.MethodPost, "/v1/mailboxes/upsert", req, &resp)
	return resp, err
}

func (b *BusBridge) UpdatePresence(ctx context.Context, mailboxID, presence string) error {
	return b.doJSON(ctx, nil, http.MethodPost, "/v1/mailboxes/presence", busUpdatePresenceRequest{
		MailboxID: mailboxID,
		Presence:  presence,
	}, nil)
}

// WakeTaskStandbyAfterSay wakes any registered bus_read(wait_ms>0) standby waiter for targetTaskID
// under taskMailboxLocks (level 1). Callers holding inner locks such as childReceiptLocks MUST pass
// SkipStandbyWake: true to Say and call this helper strictly after releasing those locks.
func (b *BusBridge) WakeTaskStandbyAfterSay(targetTaskID, msgID string) {
	if b == nil || b.server == nil || strings.TrimSpace(targetTaskID) == "" {
		return
	}
	// Acquire lockTaskMailbox after /v1/messages/say commits so if an in-flight
	// bus_read(wait_ms>0) just read an empty mailbox and is mid-registration, we
	// wait for registerBusReadStandby before waking it.
	unlock := b.lockTaskMailbox(targetTaskID)
	b.server.wakeBusReadStandbyForMsg(targetTaskID, msgID)
	unlock()
}

func (b *BusBridge) Say(ctx context.Context, req busSayRequest) (busSayResponse, error) {
	var resp busSayResponse
	err := b.doJSON(ctx, nil, http.MethodPost, "/v1/messages/say", req, &resp)
	if err == nil && !req.NoWake && !req.SkipStandbyWake && !resp.Deduplicated && b.server != nil {
		if targetTaskID, ok := parseTaskMailboxID(req.ToMailboxID); ok {
			b.WakeTaskStandbyAfterSay(targetTaskID, resp.Message.MsgID)
		}
	}
	return resp, err
}

func (b *BusBridge) ReadMessages(ctx context.Context, mailboxID string, limit int, includeRead bool, msgID string) (busReadMessagesResponse, error) {
	var resp busReadMessagesResponse
	err := b.doJSON(ctx, nil, http.MethodPost, "/v1/messages/read", busReadMessagesRequest{
		HoldPending: true,
		MailboxID:   mailboxID,
		Limit:       limit,
		IncludeRead: includeRead,
		MsgID:       strings.TrimSpace(msgID),
	}, &resp)
	return resp, err
}

func (b *BusBridge) PeekUnreadMessages(ctx context.Context, mailboxID string, limit int) (busReadMessagesResponse, error) {
	return b.PeekUnreadMessagesAfter(ctx, mailboxID, limit, 0)
}

func (b *BusBridge) PeekUnreadMessagesAfter(ctx context.Context, mailboxID string, limit int, afterSeq int64) (busReadMessagesResponse, error) {
	var resp busReadMessagesResponse
	err := b.doJSON(ctx, nil, http.MethodPost, "/v1/messages/read", busReadMessagesRequest{
		MailboxID: mailboxID,
		Limit:     limit,
		Peek:      true,
		AfterSeq:  afterSeq,
	}, &resp)
	return resp, err
}

func (b *BusBridge) AckMessages(ctx context.Context, mailboxID string, msgIDs, idemKeys []string) (busAckMessagesResponse, error) {
	var resp busAckMessagesResponse
	if len(msgIDs) == 0 && len(idemKeys) == 0 {
		return resp, nil
	}
	err := b.doJSON(ctx, nil, http.MethodPost, "/v1/messages/ack", busAckMessagesRequest{
		MailboxID:       mailboxID,
		MsgIDs:          msgIDs,
		IdempotencyKeys: idemKeys,
	}, &resp)
	return resp, err
}

func (b *BusBridge) SuppressMessagesWake(ctx context.Context, mailboxID string, msgIDs []string) (busAckMessagesResponse, error) {
	var resp busAckMessagesResponse
	if len(msgIDs) == 0 {
		return resp, nil
	}
	err := b.doJSON(ctx, nil, http.MethodPost, "/v1/messages/ack", busAckMessagesRequest{
		MailboxID:    mailboxID,
		MsgIDs:       msgIDs,
		SuppressWake: true,
	}, &resp)
	return resp, err
}

func (b *BusBridge) HookCheck(ctx context.Context, mailboxID string, peek bool) (busHookCheckResponse, error) {
	q := url.Values{}
	q.Set("mailbox_id", mailboxID)
	if peek {
		q.Set("peek", "1")
	}
	var resp busHookCheckResponse
	err := b.doJSON(ctx, nil, http.MethodGet, "/v1/hook/check?"+q.Encode(), nil, &resp)
	return resp, err
}

func (b *BusBridge) PullNews(ctx context.Context, req busPullNewsRequest) (busPullNewsResponse, error) {
	var resp busPullNewsResponse
	err := b.doJSON(ctx, nil, http.MethodPost, "/v1/news/pull", req, &resp)
	return resp, err
}

func (b *BusBridge) ClaimWake(ctx context.Context, req busClaimWakeRequest) (busClaimWakeResponse, error) {
	b.mu.RLock()
	cli := b.claimClient
	b.mu.RUnlock()
	var resp busClaimWakeResponse
	err := b.doJSON(ctx, cli, http.MethodPost, "/v1/wake/claim", req, &resp)
	return resp, err
}

func (b *BusBridge) InspectWake(ctx context.Context, ticketID, leaseOwner string, leaseSeq int64) (busInspectWakeResponse, error) {
	var resp busInspectWakeResponse
	err := b.doJSON(ctx, nil, http.MethodPost, "/v1/wake/inspect", busInspectWakeRequest{
		TicketID:   ticketID,
		LeaseOwner: leaseOwner,
		LeaseSeq:   leaseSeq,
	}, &resp)
	return resp, err
}

func (b *BusBridge) AckWake(ctx context.Context, ticketID, leaseOwner string, leaseSeq int64, consumeItems bool) error {
	return b.doJSON(ctx, nil, http.MethodPost, "/v1/wake/ack", busAckWakeRequest{
		TicketID:     ticketID,
		LeaseOwner:   leaseOwner,
		LeaseSeq:     leaseSeq,
		ConsumeItems: consumeItems,
	}, nil)
}

func (b *BusBridge) AckWakeSubset(
	ctx context.Context,
	ticketID, leaseOwner string,
	leaseSeq int64,
	consumedMsgIDs []string,
	consumedFeedSeqs []int64,
	requeueRemaining bool,
) error {
	return b.doJSON(ctx, nil, http.MethodPost, "/v1/wake/ack", busAckWakeRequest{
		TicketID:         ticketID,
		LeaseOwner:       leaseOwner,
		LeaseSeq:         leaseSeq,
		ConsumeItems:     false,
		ConsumedMsgIDs:   consumedMsgIDs,
		ConsumedFeedSeqs: consumedFeedSeqs,
		RequeueRemaining: requeueRemaining,
	}, nil)
}

func (b *BusBridge) NackWake(ctx context.Context, ticketID, leaseOwner string, leaseSeq int64, errMsg string, retryAfterMs int64) (busWakeTicket, error) {
	var resp busNackWakeResponse
	err := b.doJSON(ctx, nil, http.MethodPost, "/v1/wake/nack", busNackWakeRequest{
		TicketID:     ticketID,
		LeaseOwner:   leaseOwner,
		LeaseSeq:     leaseSeq,
		Error:        errMsg,
		RetryAfterMs: retryAfterMs,
	}, &resp)
	return resp.Ticket, err
}

func (b *BusBridge) DeferWake(ctx context.Context, ticketID, leaseOwner string, leaseSeq int64, reason string, retryAfterMs int64) (busWakeTicket, error) {
	var resp busNackWakeResponse
	err := b.doJSON(ctx, nil, http.MethodPost, "/v1/wake/nack", busNackWakeRequest{
		TicketID:     ticketID,
		LeaseOwner:   leaseOwner,
		LeaseSeq:     leaseSeq,
		Error:        reason,
		RetryAfterMs: retryAfterMs,
		DeferOnly:    true,
	}, &resp)
	return resp.Ticket, err
}

// SetFence toggles handover write-fencing on busd via POST /v1/admin/fence.
func (b *BusBridge) SetFence(ctx context.Context, fenced bool) error {
	if !b.Enabled() {
		return nil
	}
	var resp busFenceResponse
	return b.doJSON(ctx, nil, http.MethodPost, "/v1/admin/fence", busFenceRequest{
		Fenced: fenced,
	}, &resp)
}

// SnapshotTo streams a consistent standalone SQLite snapshot of busd's bus.db via
// GET /v1/admin/snapshot (supporting both local Unix socket and remote --bus-url) and
// writes it atomically to destPath. Returns (false, nil) if busd is not enabled.
func (b *BusBridge) SnapshotTo(ctx context.Context, destPath string) (bool, error) {
	if !b.Enabled() {
		return false, nil
	}
	b.mu.RLock()
	baseURL := b.baseURL
	token := b.token
	cli := b.httpClient
	b.mu.RUnlock()
	if cli == nil || baseURL == "" {
		return false, errBusUnavailable
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/admin/snapshot", nil)
	if err != nil {
		return false, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := cli.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(string(raw))
		var apiErr struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &apiErr) == nil && apiErr.Error != "" {
			msg = apiErr.Error
		}
		return false, &busAPIError{StatusCode: resp.StatusCode, Message: msg}
	}

	if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
		return false, err
	}
	tmpFile, err := os.CreateTemp(filepath.Dir(destPath), ".bus-snap-*")
	if err != nil {
		return false, err
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmpFile, resp.Body); err != nil {
		_ = tmpFile.Close()
		return false, err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return false, err
	}
	if err := tmpFile.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return false, err
	}
	cleanupTmp = false
	return true, nil
}
