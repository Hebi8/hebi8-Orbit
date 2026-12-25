package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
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
	ToMailboxID    string          `json:"to_mailbox_id"`
	FromMailboxID  string          `json:"from_mailbox_id"`
	ReplyToMsgID   string          `json:"reply_to_msg_id,omitempty"`
	Priority       string          `json:"priority,omitempty"`
	Body           string          `json:"body"`
	Meta           json.RawMessage `json:"meta,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	NoWake         bool            `json:"no_wake,omitempty"`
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

	mu          sync.RWMutex
	started     bool
	stopped     bool
	enabled     bool
	configured  bool
	managed     bool
	socketPath  string
	baseURL     string
	token       string
	httpClient  *http.Client
	claimClient *http.Client
	cmd         *exec.Cmd
	procDone    chan struct{}
	procPID     int
	pidFile           string
	instanceID        string
	lastBridgedBusSeq int64
	loopCancel  context.CancelFunc
	loopWG      sync.WaitGroup

	selfHealOnce sync.Once

	// Strict lock ordering: taskMailboxLocks (outer: WakeClaimLoop delivery & bus_read)
	// MUST always be acquired before taskSyncLocks (inner: SyncTaskFromStore & mirroring).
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

func (b *BusBridge) markPresenceReminded(attemptID string, updatedAt int64) {
	b.markSessionPresenceReminded("", "", attemptID, updatedAt)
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

func (b *BusBridge) markTaskSyncDirty(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if b == nil || taskID == "" || !b.Configured() {
		return
	}
	b.dirtySyncMu.Lock()
	b.dirtySyncTasks[taskID] = struct{}{}
	b.dirtySyncMu.Unlock()
}

func (b *BusBridge) clearTaskSyncDirty(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if b == nil || taskID == "" {
		return
	}
	b.dirtySyncMu.Lock()
	delete(b.dirtySyncTasks, taskID)
	b.dirtySyncMu.Unlock()
}

// RetryStartAndFlushSyncs retries starting a configured-but-unavailable bridge with backoff
// and flushes any task mailbox presence updates that failed during transient busd unavailability.
func (b *BusBridge) RetryStartAndFlushSyncs(parentCtx context.Context) {
	if b == nil || !b.Configured() {
		return
	}
	if !b.Enabled() {
		b.mu.Lock()
		stopped := b.stopped
		started := b.started
		canTry := !stopped && !started && (b.nextStartTryAt.IsZero() || !time.Now().Before(b.nextStartTryAt))
		if canTry {
			b.nextStartTryAt = time.Now().Add(2 * time.Second)
		}
		b.mu.Unlock()
		if !canTry {
			return
		}
		if err := b.Start(parentCtx); err != nil {
			log.Printf("hub bus: retry start session bus bridge deferred: %v", err)
			return
		}
	}
	b.FlushDirtyTaskSyncs(parentCtx)
}

func (b *BusBridge) FlushDirtyTaskSyncs(ctx context.Context) {
	if b == nil || !b.Enabled() {
		return
	}
	b.dirtySyncMu.Lock()
	if len(b.dirtySyncTasks) == 0 {
		b.dirtySyncMu.Unlock()
		return
	}
	ids := make([]string, 0, len(b.dirtySyncTasks))
	for tid := range b.dirtySyncTasks {
		ids = append(ids, tid)
	}
	b.dirtySyncMu.Unlock()
	for _, tid := range ids {
		if ctx.Err() != nil || !b.Enabled() {
			return
		}
		_ = b.SyncTaskFromStoreErr(ctx, tid)
	}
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

// Start connects to an external h8o-busd or launches a managed sidecar h8o-busd,
// syncs all unarchived Orbit tasks, and starts WakeClaimLoop.
// MUST be called strictly after Standby Gate passes (inside StartMaintenance).
func (b *BusBridge) Start(parentCtx context.Context) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.started || b.stopped {
		b.mu.Unlock()
		return nil
	}
	b.started = true
	b.mu.Unlock()

	extSock := strings.TrimSpace(protocol.ExpandPath(b.cfg.BusSocketPath))
	extURL := strings.TrimSpace(b.cfg.BusHTTPURL)
	extToken := strings.TrimSpace(b.cfg.BusHTTPToken)

	var (
		sockPath           string
		baseURL            string
		token              string
		managed            bool
		cmd                *exec.Cmd
		procDone           chan struct{}
		procPID            int
		pidFile            string
		expectedInstanceID string
	)

	switch {
	case extSock != "" || extURL != "":
		sockPath = extSock
		baseURL = strings.TrimRight(extURL, "/")
		token = extToken
		httpCli, claimCli, resolvedBase := buildBusHTTPClients(sockPath, baseURL)
		b.mu.Lock()
		if b.stopped {
			b.mu.Unlock()
			return nil
		}
		b.socketPath = sockPath
		b.baseURL = resolvedBase
		b.token = token
		b.httpClient = httpCli
		b.claimClient = claimCli
		b.managed = false
		b.configured = true
		b.mu.Unlock()

		waitCtx, waitCancel := context.WithTimeout(parentCtx, busHealthWaitTimeout)
		err := b.waitReady(waitCtx, nil, "")
		waitCancel()
		if err != nil {
			b.mu.Lock()
			b.started = false
			b.enabled = false
			b.mu.Unlock()
			return err
		}

	case b.cfg.DisableAutoBus:
		return nil

	default:
		binPath, explicit := b.resolveBusBinary()
		if binPath == "" {
			// Silent no-op for unit tests where Executable/BusBin are unset.
			return nil
		}
		b.mu.Lock()
		b.configured = true
		b.mu.Unlock()
		fi, err := os.Stat(binPath)
		if err != nil || fi.IsDir() {
			if explicit {
				b.mu.Lock()
				b.started = false
				b.mu.Unlock()
				return fmt.Errorf("configured h8o-busd binary not found at %s", binPath)
			}
			b.mu.Lock()
			b.started = false
			b.mu.Unlock()
			log.Printf("hub bus: sibling h8o-busd not found at %s; session bus disabled", binPath)
			b.maybeScheduleCompanionSelfHeal(parentCtx)
			return nil
		}

		busDir := filepath.Join(b.cfg.DataDir, "busd")
		logsDir := filepath.Join(b.cfg.DataDir, "logs")
		if err := os.MkdirAll(busDir, 0o700); err != nil {
			b.mu.Lock()
			b.started = false
			b.mu.Unlock()
			return fmt.Errorf("mkdir busd dir: %w", err)
		}
		if err := os.MkdirAll(logsDir, 0o755); err != nil {
			b.mu.Lock()
			b.started = false
			b.mu.Unlock()
			return fmt.Errorf("mkdir busd logs dir: %w", err)
		}

		pidFile = filepath.Join(busDir, "busd.pid")
		var launchErr error
		sockPath, baseURL, token, cmd, procDone, procPID, expectedInstanceID, launchErr = b.launchManagedBusd(parentCtx, binPath, busDir, logsDir, pidFile)
		if launchErr != nil {
			b.mu.Lock()
			b.started = false
			b.cmd = nil
			b.procDone = nil
			b.procPID = 0
			b.pidFile = ""
			b.instanceID = ""
			b.enabled = false
			b.mu.Unlock()
			return launchErr
		}
		managed = true
	}

	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		if managed && cmd != nil {
			terminateBusProcess(cmd, procDone)
			removePIDFileIfMatches(pidFile, procPID)
		}
		return nil
	}
	b.enabled = true
	loopCtx, loopCancel := context.WithCancel(parentCtx)
	b.loopCancel = loopCancel
	b.loopWG.Add(2)
	if managed && procDone != nil {
		b.loopWG.Add(1)
		go func(done <-chan struct{}, genInstanceID, genPIDFile string, genPID int, cancelGen context.CancelFunc) {
			defer b.loopWG.Done()
			select {
			case <-loopCtx.Done():
				return
			case <-done:
			}
			cancelGen()
			removePIDFileIfMatches(genPIDFile, genPID)
			b.mu.Lock()
			if !b.stopped && b.procDone == done && b.instanceID == genInstanceID {
				b.enabled = false
				b.started = false
				b.cmd = nil
				b.procDone = nil
				b.procPID = 0
				b.pidFile = ""
				b.instanceID = ""
				b.loopCancel = nil
			}
			b.mu.Unlock()
			log.Printf("hub bus: managed h8o-busd exited unexpectedly (pid=%d instance_id=%q); scheduled for maintenance relaunch", genPID, genInstanceID)
		}(procDone, expectedInstanceID, pidFile, procPID, loopCancel)
	}
	b.mu.Unlock()

	// Initial mailbox state sync for all unarchived Orbit tasks + any dirty queued task syncs.
	syncCtx, syncCancel := context.WithTimeout(loopCtx, 10*time.Second)
	b.syncAllUnarchivedTasks(syncCtx)
	b.FlushDirtyTaskSyncs(syncCtx)
	syncCancel()

	// Launch WakeClaimLoop(host_id="orbit-hub").
	go func() {
		defer b.loopWG.Done()
		b.runWakeClaimLoop(loopCtx)
	}()

	// Launch unified busd change stream watcher (meta.bus_seq -> bus.state_changed).
	go func() {
		defer b.loopWG.Done()
		b.watchBusChangesLoop(loopCtx)
	}()

	log.Printf("hub bus: connected to h8o-busd (managed=%v socket=%q url=%q pid=%d instance_id=%q)", managed, sockPath, baseURL, procPID, expectedInstanceID)
	return nil
}

func (b *BusBridge) launchManagedBusd(parentCtx context.Context, binPath, busDir, logsDir, pidFile string) (
	sockPath, baseURL, token string,
	cmd *exec.Cmd,
	procDone chan struct{},
	procPID int,
	instanceID string,
	err error,
) {
	dbPath := filepath.Join(busDir, "bus.db")
	logPath := filepath.Join(logsDir, "busd.log")

	for attempt := 0; attempt < 2; attempt++ {
		if parentCtx.Err() != nil {
			return "", "", "", nil, nil, 0, "", parentCtx.Err()
		}
		b.mu.RLock()
		stopped := b.stopped
		b.mu.RUnlock()
		if stopped {
			return "", "", "", nil, nil, 0, "", nil
		}

		sockPath = ""
		baseURL = ""
		token = ""
		instanceID = "bus_" + ulid.Make().String()

		args := []string{
			"up",
			"--db", dbPath,
			"--parent-pid", strconv.Itoa(os.Getpid()),
			"--instance-id", instanceID,
		}
		if busSupportsUnixSocket() {
			sockPath = filepath.Join(busDir, "busd.sock")
			waitLimit := 3 * time.Second
			if attempt > 0 {
				waitLimit = 1500 * time.Millisecond
			}
			waitOrReleaseStaleManagedSocket(parentCtx, sockPath, pidFile, waitLimit)
			args = append(args, "--socket", sockPath)
		} else {
			listenAddr, aErr := allocateLoopbackAddr()
			if aErr != nil {
				return "", "", "", nil, nil, 0, "", fmt.Errorf("allocate loopback port for h8o-busd: %w", aErr)
			}
			tok, tErr := randomHexToken(16)
			if tErr != nil {
				return "", "", "", nil, nil, 0, "", fmt.Errorf("generate h8o-busd token: %w", tErr)
			}
			baseURL = "http://" + listenAddr
			token = tok
			args = append(args, "--socket=", "--http-listen", listenAddr, "--http-token", tok)
		}

		logFile, oErr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if oErr != nil {
			return "", "", "", nil, nil, 0, "", fmt.Errorf("open busd log %s: %w", logPath, oErr)
		}

		cmd = exec.Command(binPath, args...)
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		if sErr := cmd.Start(); sErr != nil {
			_ = logFile.Close()
			return "", "", "", nil, nil, 0, "", fmt.Errorf("start h8o-busd (%s): %w", binPath, sErr)
		}
		_ = logFile.Close()
		procPID = cmd.Process.Pid
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(procPID)+"\n"), 0o600)
		procDone = make(chan struct{})
		go func(c *exec.Cmd, done chan struct{}) {
			_ = c.Wait()
			close(done)
		}(cmd, procDone)

		httpCli, claimCli, resolvedBase := buildBusHTTPClients(sockPath, baseURL)
		b.mu.Lock()
		if b.stopped {
			b.mu.Unlock()
			terminateBusProcess(cmd, procDone)
			removePIDFileIfMatches(pidFile, procPID)
			return "", "", "", nil, nil, 0, "", nil
		}
		b.socketPath = sockPath
		b.baseURL = resolvedBase
		b.token = token
		b.httpClient = httpCli
		b.claimClient = claimCli
		b.managed = true
		b.cmd = cmd
		b.procDone = procDone
		b.procPID = procPID
		b.pidFile = pidFile
		b.instanceID = instanceID
		b.mu.Unlock()

		waitCtx, waitCancel := context.WithTimeout(parentCtx, busHealthWaitTimeout)
		waitErr := b.waitReady(waitCtx, procDone, instanceID)
		waitCancel()
		if waitErr == nil {
			return sockPath, baseURL, token, cmd, procDone, procPID, instanceID, nil
		}

		terminateBusProcess(cmd, procDone)
		removePIDFileIfMatches(pidFile, procPID)
		err = waitErr

		// Retry once if the child exited prematurely (e.g., transient socket/port release race after a crash-restart).
		if attempt == 0 && parentCtx.Err() == nil {
			select {
			case <-procDone:
				continue
			default:
			}
		}
		return "", "", "", nil, nil, 0, "", err
	}
	return "", "", "", nil, nil, 0, "", err
}

func waitOrReleaseStaleManagedSocket(ctx context.Context, sockPath, pidFile string, maxWait time.Duration) {
	if sockPath == "" {
		return
	}
	conn, err := net.DialTimeout("unix", sockPath, 150*time.Millisecond)
	if err != nil {
		return
	}
	_ = conn.Close()

	// Probe /v1/healthz on the existing socket to identify the lingering managed busd PID.
	stalePID := 0
	probeCli, _, probeBase := buildBusHTTPClients(sockPath, "")
	probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	if req, rErr := http.NewRequestWithContext(probeCtx, http.MethodGet, probeBase+"/v1/healthz", nil); rErr == nil {
		if resp, dErr := probeCli.Do(req); dErr == nil {
			var h busHealthResponse
			_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&h)
			_ = resp.Body.Close()
			if h.PID > 0 && h.PID != os.Getpid() {
				stalePID = h.PID
			}
		}
	}
	cancel()
	if stalePID == 0 {
		if recorded := readPIDFile(pidFile); recorded > 0 && recorded != os.Getpid() {
			stalePID = recorded
		}
	}
	if stalePID > 0 {
		_ = signalBusPIDGraceful(stalePID)
	}

	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return
		}
		c, dErr := net.DialTimeout("unix", sockPath, 100*time.Millisecond)
		if dErr != nil {
			return
		}
		_ = c.Close()
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func readPIDFile(path string) int {
	if path == "" {
		return 0
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

func removePIDFileIfMatches(path string, expectedPID int) {
	if path == "" || expectedPID <= 0 {
		return
	}
	if readPIDFile(path) == expectedPID {
		_ = os.Remove(path)
	}
}

func (b *BusBridge) maybeScheduleCompanionSelfHeal(parentCtx context.Context) {
	if b == nil || b.server == nil || b.server.updates == nil {
		return
	}
	b.selfHealOnce.Do(func() {
		b.server.startBG(func() {
			healCtx, cancel := context.WithTimeout(parentCtx, 60*time.Second)
			defer cancel()
			installed, err := b.server.selfHealBusBinary(healCtx)
			if err != nil {
				log.Printf("hub bus: companion h8o-busd self-heal skipped: %v", err)
				return
			}
			if !installed || parentCtx.Err() != nil {
				return
			}
			b.mu.RLock()
			stopped := b.stopped
			b.mu.RUnlock()
			if stopped {
				return
			}
			if startErr := b.Start(parentCtx); startErr != nil {
				log.Printf("hub bus: failed starting self-healed h8o-busd: %v", startErr)
			}
		})
	})
}

// Stop cancels WakeClaimLoop, waits for it to exit, and gracefully terminates the managed h8o-busd sidecar.
const (
	busChangeWaitMs         = 20000
	busChangeCoalesceWindow = 25 * time.Millisecond
)

func (b *BusBridge) waitEvents(ctx context.Context, afterSeq int64, waitMs int) (int64, error) {
	if afterSeq < 0 {
		afterSeq = 0
	}
	if waitMs < 0 {
		waitMs = 0
	}
	if waitMs > 25000 {
		waitMs = 25000
	}
	b.mu.RLock()
	cli := b.claimClient
	b.mu.RUnlock()
	if cli == nil {
		return 0, errors.New("bus bridge disabled")
	}
	q := url.Values{}
	q.Set("after_seq", strconv.FormatInt(afterSeq, 10))
	q.Set("wait_ms", strconv.Itoa(waitMs))
	var out struct {
		BusSeq int64 `json:"bus_seq"`
	}
	if err := b.doJSON(ctx, cli, http.MethodGet, "/v1/events/wait?"+q.Encode(), nil, &out); err != nil {
		return 0, err
	}
	return out.BusSeq, nil
}

func (b *BusBridge) watchBusChangesLoop(ctx context.Context) {
	if b == nil || b.server == nil {
		return
	}
	b.mu.RLock()
	afterSeq := b.lastBridgedBusSeq
	b.mu.RUnlock()
	seeded := false
	for {
		if ctx.Err() != nil {
			return
		}
		if !b.Enabled() {
			return
		}
		if !seeded {
			seq, err := b.waitEvents(ctx, 0, 0)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(250 * time.Millisecond):
					continue
				}
			}
			seeded = true
			if seq > 0 && seq != afterSeq {
				if b.server.store != nil {
					ev, aErr := b.server.store.AppendGlobalEvent(ctx, protocol.EventBusStateChanged, protocol.ActorSystem, "busd", map[string]any{
						"source": "busd",
						"busSeq": seq,
					})
					if aErr != nil {
						if ctx.Err() != nil {
							return
						}
						seeded = false
						select {
						case <-ctx.Done():
							return
						case <-time.After(250 * time.Millisecond):
							continue
						}
					}
					b.server.broker.Broadcast(ev)
				}
				afterSeq = seq
				b.mu.Lock()
				if seq > b.lastBridgedBusSeq || seq < b.lastBridgedBusSeq {
					b.lastBridgedBusSeq = seq
				}
				b.mu.Unlock()
			}
		}

		nextSeq, err := b.waitEvents(ctx, afterSeq, busChangeWaitMs)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(250 * time.Millisecond):
				continue
			}
		}
		if nextSeq <= afterSeq {
			continue
		}

		// Coalesce rapid bursts within a short window before emitting a single Hub event.
		coalesceDeadline := time.Now().Add(busChangeCoalesceWindow)
		for {
			rem := time.Until(coalesceDeadline)
			if rem <= 0 {
				break
			}
			waitMs := int(rem.Milliseconds())
			if waitMs <= 0 {
				break
			}
			newerSeq, wErr := b.waitEvents(ctx, nextSeq, waitMs)
			if wErr != nil || newerSeq <= nextSeq {
				break
			}
			nextSeq = newerSeq
		}
		if ctx.Err() != nil {
			return
		}
		if b.server.store != nil {
			ev, aErr := b.server.store.AppendGlobalEvent(ctx, protocol.EventBusStateChanged, protocol.ActorSystem, "busd", map[string]any{
				"source": "busd",
				"busSeq": nextSeq,
			})
			if aErr != nil {
				if ctx.Err() != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(250 * time.Millisecond):
					continue
				}
			}
			b.server.broker.Broadcast(ev)
		}
		afterSeq = nextSeq
		b.mu.Lock()
		b.lastBridgedBusSeq = nextSeq
		b.mu.Unlock()
	}
}

func (b *BusBridge) Stop() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return
	}
	b.stopped = true
	b.enabled = false
	cancel := b.loopCancel
	cmd := b.cmd
	procDone := b.procDone
	procPID := b.procPID
	pidFile := b.pidFile
	managed := b.managed
	b.cmd = nil
	b.procDone = nil
	b.procPID = 0
	b.pidFile = ""
	b.instanceID = ""
	b.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	b.loopWG.Wait()

	if managed && cmd != nil {
		terminateBusProcess(cmd, procDone)
		removePIDFileIfMatches(pidFile, procPID)
	}
}

func terminateBusProcess(cmd *exec.Cmd, procDone <-chan struct{}) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = signalBusGraceful(cmd.Process)
	if procDone == nil {
		return
	}
	select {
	case <-procDone:
		return
	case <-time.After(busStopGraceTimeout):
		_ = cmd.Process.Kill()
		<-procDone
	}
}

func (b *BusBridge) resolveBusBinary() (path string, explicit bool) {
	if v := strings.TrimSpace(b.cfg.BusBin); v != "" {
		return protocol.ExpandPath(v), true
	}
	if v := strings.TrimSpace(os.Getenv("ORBIT_BUSD_BIN")); v != "" {
		return protocol.ExpandPath(v), true
	}
	if exe := strings.TrimSpace(b.cfg.Executable); exe != "" {
		return filepath.Join(filepath.Dir(exe), busBinaryName()), false
	}
	return "", false
}

func buildBusHTTPClients(sockPath, baseURL string) (*http.Client, *http.Client, string) {
	var transport *http.Transport
	resolvedBase := strings.TrimRight(baseURL, "/")
	if sockPath != "" {
		resolvedBase = "http://busd.local"
		dialer := &net.Dialer{Timeout: 3 * time.Second}
		transport = &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", sockPath)
			},
			MaxIdleConns:       16,
			IdleConnTimeout:    60 * time.Second,
			DisableCompression: false,
			ForceAttemptHTTP2:  false,
		}
	} else {
		transport = &http.Transport{
			MaxIdleConns:    16,
			IdleConnTimeout: 60 * time.Second,
		}
	}
	httpCli := &http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
	}
	claimCli := &http.Client{
		Transport: transport,
		Timeout:   35 * time.Second,
	}
	return httpCli, claimCli, resolvedBase
}

func allocateLoopbackAddr() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr, nil
}

func randomHexToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (b *BusBridge) waitReady(ctx context.Context, procDone <-chan struct{}, expectedInstanceID string) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	var lastErr error
	for {
		h, err := b.Healthz(ctx)
		if err == nil && h.Status == "ok" {
			if expectedInstanceID == "" || h.InstanceID == expectedInstanceID {
				return nil
			}
			lastErr = fmt.Errorf("stale h8o-busd instance_id %q (waiting for %q)", h.InstanceID, expectedInstanceID)
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("h8o-busd did not become healthy within %s: %w", busHealthWaitTimeout, lastErr)
			}
			return fmt.Errorf("h8o-busd did not become healthy within %s: %w", busHealthWaitTimeout, ctx.Err())
		case <-procDone:
			return fmt.Errorf("h8o-busd exited prematurely during startup (last probe err: %v)", lastErr)
		case <-ticker.C:
		}
	}
}

func (b *BusBridge) doJSON(ctx context.Context, cli *http.Client, method, endpoint string, reqBody any, out any) error {
	b.mu.RLock()
	baseURL := b.baseURL
	token := b.token
	if cli == nil {
		cli = b.httpClient
	}
	b.mu.RUnlock()
	if cli == nil || baseURL == "" {
		return errBusUnavailable
	}

	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+endpoint, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, busMaxResponseBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errPayload struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &errPayload)
		msg := strings.TrimSpace(errPayload.Error)
		if msg == "" {
			msg = strings.TrimSpace(string(data))
		}
		return &busAPIError{StatusCode: resp.StatusCode, Message: msg}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode busd response %s: %w", endpoint, err)
		}
	}
	return nil
}

func (b *BusBridge) doRawJSON(ctx context.Context, method, endpoint string, reqBody any) (int, []byte, error) {
	b.mu.RLock()
	baseURL := b.baseURL
	token := b.token
	cli := b.httpClient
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

func (b *BusBridge) Say(ctx context.Context, req busSayRequest) (busSayResponse, error) {
	var resp busSayResponse
	err := b.doJSON(ctx, nil, http.MethodPost, "/v1/messages/say", req, &resp)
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

// --- Orbit Task Mailbox Helpers & Lifecycle Sync ---

func taskMailboxID(taskID string) string {
	taskID = strings.TrimSpace(taskID)
	if strings.HasPrefix(taskID, "task:") {
		return taskID
	}
	return "task:" + taskID
}

func parseTaskMailboxID(mailboxID string) (string, bool) {
	v := strings.TrimSpace(mailboxID)
	if strings.HasPrefix(v, "task:") {
		id := strings.TrimSpace(strings.TrimPrefix(v, "task:"))
		return id, id != ""
	}
	if strings.HasPrefix(v, "tsk_") {
		return v, true
	}
	return "", false
}

func spawnMailboxID(projectID string) string {
	projectID = strings.TrimSpace(projectID)
	if strings.HasPrefix(projectID, "spawn:") {
		return projectID
	}
	return "spawn:" + projectID
}

func parseSpawnMailboxID(mailboxID string) (string, bool) {
	v := strings.TrimSpace(mailboxID)
	if strings.HasPrefix(v, "spawn:") {
		id := strings.TrimSpace(strings.TrimPrefix(v, "spawn:"))
		return id, id != ""
	}
	return "", false
}

// ensureBusSpawnMailbox verifies that projectID exists and is unarchived (and not _pa),
// and guarantees the virtual spawn:<projectID> mailbox exists in h8o-busd bound to orbit-hub.
func (s *Server) ensureBusSpawnMailbox(ctx context.Context, projectID string) (protocol.ProjectView, int, string, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return protocol.ProjectView{}, http.StatusBadRequest, "ERR_INVALID_TARGET", errors.New("spawn mailbox requires a projectId")
	}
	if projectID == protocol.PAProjectID {
		return protocol.ProjectView{}, http.StatusForbidden, "ERR_FORBIDDEN", fmt.Errorf("cannot use spawn:%s for Hebi8 singleton project", projectID)
	}
	proj, err := s.store.GetProject(ctx, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return protocol.ProjectView{}, http.StatusNotFound, "ERR_PROJECT_NOT_FOUND", fmt.Errorf("project %s not found", projectID)
	}
	if err != nil {
		return protocol.ProjectView{}, http.StatusInternalServerError, "ERR_PROJECT_LOOKUP", err
	}
	if proj.Archived {
		return protocol.ProjectView{}, http.StatusConflict, "ERR_PROJECT_ARCHIVED", fmt.Errorf("project %s is archived", projectID)
	}
	if err := s.registerBusSpawnMailbox(ctx, proj); err != nil {
		st := http.StatusBadGateway
		var apiErr *busAPIError
		if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode <= 599 {
			st = apiErr.StatusCode
		}
		return protocol.ProjectView{}, st, "ERR_BUS_UPSTREAM", err
	}
	return proj, http.StatusOK, "", nil
}

func (s *Server) registerBusSpawnMailbox(ctx context.Context, proj protocol.ProjectView) error {
	if !s.bus.Enabled() {
		return nil
	}
	title := "Spawn · " + proj.DisplayName
	if strings.TrimSpace(proj.DisplayName) == "" {
		title = "Spawn · " + proj.ProjectID
	}
	_, err := s.bus.UpsertMailbox(ctx, busUpsertMailboxRequest{
		MailboxID: spawnMailboxID(proj.ProjectID),
		Title:     &title,
		HostKind:  busStrPtr(busOrbitHostKind),
		HostID:    busStrPtr(busOrbitHostID),
		Lifecycle: busStrPtr("active"),
		Presence:  busStrPtr("idle"),
	})
	return err
}

func busStrPtr(v string) *string { return &v }

func (b *BusBridge) syncAllUnarchivedTasks(ctx context.Context) {
	if !b.Enabled() || b.server == nil {
		return
	}
	tasks, err := b.server.store.ListUnarchivedTasksForBus(ctx)
	if err != nil {
		log.Printf("hub bus: failed listing unarchived tasks for initial sync: %v", err)
		return
	}
	for _, t := range tasks {
		if ctx.Err() != nil {
			b.markTaskSyncDirty(t.TaskID)
			continue
		}
		b.SyncTaskFromStore(ctx, t.TaskID)
	}
}

// ensureBusTaskMailboxLocked guarantees task:<taskID> exists in h8o-busd bound to
// host_id="orbit-hub" with authoritative lifecycle and presence from Orbit Store.
// Callers MUST hold b.lockTaskSync(task.TaskID) and pass a fresh mailbox snapshot.
func (s *Server) ensureBusTaskMailboxLocked(ctx context.Context, task store.TaskMailboxState) error {
	if !s.bus.Enabled() {
		return nil
	}
	lifecycle := "active"
	if task.Archived {
		lifecycle = "archived"
	} else if task.State == protocol.TaskStateCancelled && !task.Steering {
		lifecycle = "cancelled"
	}
	presence := "idle"
	if task.ActiveAttemptID != "" || task.Steering {
		presence = "running"
	}
	if !task.Archived && (task.Stopped || task.ResumedAt > 0) {
		if err := s.suppressOrdinaryChildReceiptsWakeUpTo(ctx, task.TaskID, task.Stopped, task.ResumedAt-1); err != nil {
			return err
		}
	}
	_, err := s.bus.UpsertMailbox(ctx, busUpsertMailboxRequest{
		MailboxID: taskMailboxID(task.TaskID),
		Title:     &task.Title,
		HostKind:  busStrPtr(busOrbitHostKind),
		HostID:    busStrPtr(busOrbitHostID),
		Lifecycle: &lifecycle,
		Presence:  &presence,
	})
	return err
}

// lockTaskMailbox acquires the outer per-task mutex serializing WakeClaimLoop ticket
// delivery against concurrent bus_read calls on the same task mailbox.
func (b *BusBridge) lockTaskMailbox(taskID string) func() {
	b.taskMailboxMu.Lock()
	mu, ok := b.taskMailboxLocks[taskID]
	if !ok {
		mu = &sync.Mutex{}
		b.taskMailboxLocks[taskID] = mu
	}
	b.taskMailboxMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (b *BusBridge) lockTaskSync(taskID string) func() {
	b.taskSyncMu.Lock()
	mu, ok := b.taskSyncLocks[taskID]
	if !ok {
		mu = &sync.Mutex{}
		b.taskSyncLocks[taskID] = mu
	}
	b.taskSyncMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// SyncTaskFromStoreErr serializes mailbox state synchronization per taskID and reads the
// latest authoritative task state from Orbit SQLite so fast-finishing attempts can never
// be overwritten by an out-of-order "running" update.
func (b *BusBridge) SyncTaskFromStoreErr(ctx context.Context, taskID string) error {
	taskID = strings.TrimSpace(taskID)
	if b == nil || b.server == nil || taskID == "" {
		return nil
	}
	if !b.Enabled() {
		if b.Configured() {
			b.markTaskSyncDirty(taskID)
			return errBusUnavailable
		}
		return nil
	}
	unlock := b.lockTaskSync(taskID)
	defer unlock()
	if !b.Enabled() {
		if b.Configured() {
			b.markTaskSyncDirty(taskID)
			return errBusUnavailable
		}
		return nil
	}
	syncCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	task, err := b.server.store.GetTaskMailboxState(syncCtx, taskID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			_, uErr := b.UpsertMailbox(syncCtx, busUpsertMailboxRequest{
				MailboxID: taskMailboxID(taskID),
				HostKind:  busStrPtr(busOrbitHostKind),
				HostID:    busStrPtr(busOrbitHostID),
				Lifecycle: busStrPtr("archived"),
				Presence:  busStrPtr("idle"),
			})
			return uErr
		}
		return err
	}
	if err := b.server.ensureBusTaskMailboxLocked(syncCtx, task); err != nil {
		b.markTaskSyncDirty(taskID)
		return err
	}
	b.clearTaskSyncDirty(taskID)
	return nil
}

// SyncTaskFromStore serializes mailbox state synchronization per taskID and queues failed updates for retry.
func (b *BusBridge) SyncTaskFromStore(ctx context.Context, taskID string) {
	if err := b.SyncTaskFromStoreErr(ctx, taskID); err != nil {
		b.markTaskSyncDirty(taskID)
		log.Printf("hub bus: sync task %s from store error (queued for retry): %v", strings.TrimSpace(taskID), err)
	}
}

// syncBusTaskPresenceFromStore reloads task state from SQLite (serialized per taskID)
// and updates busd mailbox presence/lifecycle.
func (s *Server) syncBusTaskPresenceFromStore(ctx context.Context, taskID string) {
	if s.bus == nil {
		return
	}
	s.bus.SyncTaskFromStore(ctx, taskID)
}

// syncBusTaskTreeFromStore synchronizes a parent task and all affected child tasks to busd.
func (s *Server) syncBusTaskTreeFromStore(ctx context.Context, taskIDs []string) {
	if s.bus == nil || !s.bus.Enabled() {
		return
	}
	seen := make(map[string]struct{}, len(taskIDs))
	for _, id := range taskIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		s.bus.SyncTaskFromStore(ctx, id)
	}
}

// mirrorPendingInputToBus mirrors a plain queued followup onto the running task's busd mailbox
// so the active turn can discover and consume it mid-flight via bus_read / hook-check / unread piggyback.
func (s *Server) mirrorPendingInputToBus(ctx context.Context, task protocol.TaskSummary, pi protocol.PendingInput, actorKind protocol.ActorKind, actorID string) {
	s.mirrorPendingInputToBusWithKey(ctx, task, pi, actorKind, actorID, "pending_input:"+pi.InputID)
}

func (s *Server) mirrorPendingInputToBusWithKey(ctx context.Context, task protocol.TaskSummary, pi protocol.PendingInput, actorKind protocol.ActorKind, actorID, idemKey string) {
	if !s.bus.Enabled() {
		return
	}
	if pi.Kind != protocol.PendingInputFollowup || strings.TrimSpace(pi.Body) == "" {
		return
	}
	if strings.HasPrefix(strings.TrimSpace(actorID), "bus:") {
		return
	}
	mCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()

	// Serialize with presence sync and verify from Orbit Store that the task is still actively running
	// before mirroring, so we never overwrite an already-idle mailbox with stale "running".
	unlock := s.bus.lockTaskSync(task.TaskID)
	defer unlock()
	if !s.bus.Enabled() {
		return
	}
	liveTask, err := s.store.GetTaskMailboxState(mCtx, task.TaskID)
	if err != nil || liveTask.Archived {
		return
	}
	if err := s.ensureBusTaskMailboxLocked(mCtx, liveTask); err != nil {
		log.Printf("hub bus: mirror pending input ensure mailbox %s failed: %v", task.TaskID, err)
		return
	}
	if strings.TrimSpace(liveTask.ActiveAttemptID) == "" {
		return
	}
	if eligible, eErr := s.store.IsPendingInputBusMirrorEligible(mCtx, task.TaskID, pi.InputID); eErr != nil || !eligible {
		return
	}

	fromMailbox := "user"
	var env busMessageEnvelope
	if actorKind == protocol.ActorAgent {
		if delegatedFrom, _ := pi.Payload["delegatedFromTaskId"].(string); strings.TrimSpace(delegatedFrom) != "" {
			if senderTask, sErr := s.store.GetTask(mCtx, strings.TrimSpace(delegatedFrom)); sErr == nil {
				fromMailbox = taskMailboxID(senderTask.TaskID)
				env = s.buildAuthoritativeTaskEnvelope(mCtx, senderTask, false)
			}
		}
		if env.Tier == "" {
			if trimmed := strings.TrimSpace(actorID); trimmed != "" {
				fromMailbox = trimmed
			} else {
				fromMailbox = "agent"
			}
			env = s.buildAuthoritativeActorEnvelope(protocol.ActorAgent)
		}
	} else {
		switch actorKind {
		case protocol.ActorPA:
			fromMailbox = "pa"
		case protocol.ActorSystem:
			fromMailbox = "system"
		}
		env = s.buildAuthoritativeActorEnvelope(actorKind)
	}

	metaRaw := mergeAuthoritativeBusMeta(nil, env, nil, map[string]any{
		"pending_input_id": pi.InputID,
	})
	if strings.TrimSpace(idemKey) == "" {
		idemKey = "pending_input:" + pi.InputID
	}
	priority := "normal"
	if store.IsDirectHumanFollowup(actorKind, pi.Source, pi.Payload) {
		priority = "urgent"
	}
	if _, err := s.bus.Say(mCtx, busSayRequest{
		ToMailboxID:    taskMailboxID(task.TaskID),
		FromMailboxID:  fromMailbox,
		Priority:       priority,
		NoWake:         true,
		Body:           pi.Body,
		Meta:           metaRaw,
		IdempotencyKey: idemKey,
	}); err != nil {
		log.Printf("hub bus: mirror pending input %s on task %s failed: %v", pi.InputID, task.TaskID, err)
	}
}

// ackPendingInputMirror synchronously marks all unread pending_input mirror messages for inputID
// on taskID as read in busd so withdrawn/replaced/dispatched inputs never linger as stale mirrors.
func (s *Server) ackPendingInputMirror(ctx context.Context, taskID, inputID string) {
	taskID = strings.TrimSpace(taskID)
	inputID = strings.TrimSpace(inputID)
	if !s.bus.Enabled() || taskID == "" || inputID == "" {
		return
	}
	aCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()

	unlock := s.bus.lockTaskSync(taskID)
	defer unlock()
	if !s.bus.Enabled() {
		return
	}
	mb := taskMailboxID(taskID)
	var matchMsgIDs []string
	var afterSeq int64
	for page := 0; page < 20; page++ {
		peekResp, err := s.bus.PeekUnreadMessagesAfter(aCtx, mb, 100, afterSeq)
		if err != nil || len(peekResp.Messages) == 0 {
			break
		}
		for _, m := range peekResp.Messages {
			if extractPendingInputIDFromMeta(m.Meta) == inputID {
				matchMsgIDs = append(matchMsgIDs, m.MsgID)
			}
		}
		afterSeq = peekResp.Messages[len(peekResp.Messages)-1].MsgSeq
		if len(peekResp.Messages) < 100 {
			break
		}
	}
	_, _ = s.bus.AckMessages(aCtx, mb, matchMsgIDs, []string{"pending_input:" + inputID})
}

// ackPendingInputMirrorAsync best-effort marks a deleted, steered, or natively-dispatched
// pending_input mirror message as read in busd so stale mirrors do not accumulate.
func (s *Server) ackPendingInputMirrorAsync(taskID, inputID string) {
	taskID = strings.TrimSpace(taskID)
	inputID = strings.TrimSpace(inputID)
	if !s.bus.Enabled() || taskID == "" || inputID == "" {
		return
	}
	s.startBG(func() {
		s.ackPendingInputMirror(context.Background(), taskID, inputID)
	})
}

// refreshPendingInputMirror replaces any stale busd mirror for pi.InputID with an up-to-date
// mirror containing the newly edited body (if taskID still has an active attempt AND pi remains
// eligible for bus mirroring without route/adapter/config/refTasks overrides).
func (s *Server) refreshPendingInputMirror(ctx context.Context, taskID string, pi protocol.PendingInput, actorKind protocol.ActorKind, actorID string) {
	if !s.bus.Enabled() || pi.Kind != protocol.PendingInputFollowup {
		return
	}
	s.ackPendingInputMirror(ctx, taskID, pi.InputID)
	eligible, eErr := s.store.IsPendingInputBusMirrorEligible(ctx, taskID, pi.InputID)
	if eErr != nil || !eligible {
		return
	}
	if task, err := s.store.GetTask(ctx, taskID); err == nil && strings.TrimSpace(task.ActiveAttemptID) != "" {
		idemKey := fmt.Sprintf("pending_input:%s:v%d", pi.InputID, pi.UpdatedAt)
		s.mirrorPendingInputToBusWithKey(ctx, task, pi, actorKind, actorID, idemKey)
	}
}

// --- WakeClaimLoop ---

func (b *BusBridge) runWakeClaimLoop(ctx context.Context) {
	leaseOwner := "orbit-hub:" + ulid.Make().String()
	backoff := 200 * time.Millisecond

	for {
		if ctx.Err() != nil {
			return
		}
		if b.server.fenced.Load() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		resp, err := b.ClaimWake(ctx, busClaimWakeRequest{
			HostID:     busOrbitHostID,
			LeaseOwner: leaseOwner,
			Limit:      10,
			LeaseMs:    busClaimLeaseMs,
			WaitMs:     busClaimWaitMs,
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff *= 2
			if backoff > 5*time.Second {
				backoff = 5 * time.Second
			}
			continue
		}
		backoff = 200 * time.Millisecond
		for _, tk := range resp.Tickets {
			for b.server.fenced.Load() {
				select {
				case <-ctx.Done():
					return
				case <-time.After(200 * time.Millisecond):
				}
			}
			if ctx.Err() != nil {
				return
			}
			b.processWakeTicket(ctx, leaseOwner, tk)
		}
	}
}

func (b *BusBridge) nackWakeWithAlert(ctx context.Context, taskID string, tk busWakeTicket, leaseOwner, errMsg string, retryAfterMs int64) {
	nacked, nErr := b.NackWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, errMsg, retryAfterMs)
	if nErr != nil {
		return
	}
	if nacked.State == "failed" {
		alertTitle := "唤醒消息进入死信队列"
		alertSummary := fmt.Sprintf(
			"唤醒票 %s（原因=%s，重试 %d 次失败）已隔离为死信（failed），后续消息已自动解除队头阻塞。最后错误：%s",
			tk.TicketID, tk.Reason, nacked.Attempts, strings.TrimSpace(nacked.LastError),
		)
		if ev, aErr := b.server.store.RecordTaskBusAlert(ctx, taskID, "dlq:"+tk.TicketID, alertTitle, alertSummary, map[string]any{
			"reason":    "wake_ticket_dead_letter",
			"ticketId":  tk.TicketID,
			"mailboxId": tk.MailboxID,
			"attempts":  nacked.Attempts,
			"msgIds":    tk.MsgIDs,
			"lastError": nacked.LastError,
		}); aErr == nil && ev.Seq > 0 {
			b.server.broker.Broadcast(ev)
			b.server.mirrorHebi8ParticipatedEventsToBus(ctx, []protocol.EventRecord{ev})
		}
	}
}

func (b *BusBridge) processWakeTicket(ctx context.Context, leaseOwner string, tk busWakeTicket) {
	if !b.server.enterWrite() {
		return
	}
	defer b.server.writeGate.RUnlock()

	if projectID, isSpawn := parseSpawnMailboxID(tk.MailboxID); isSpawn {
		b.processSpawnWakeTicket(ctx, leaseOwner, tk, projectID)
		return
	}

	taskID, ok := parseTaskMailboxID(tk.MailboxID)
	if !ok {
		_ = b.AckWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, false)
		return
	}

	// Serialize WakeClaimLoop delivery with bus_read on the same task mailbox so a direct
	// message can never be both inspected/delivered by WakeClaimLoop and consumed by bus_read.
	unlockMailbox := b.lockTaskMailbox(taskID)
	defer unlockMailbox()

	// Crash-recovery idempotency guard: if this ticket was already durably committed to Orbit Store
	// before a prior crash (prior to AckWake), replay the exact saved consumed subset without double delivery.
	if receipt, delivered, dErr := b.server.store.GetBusWakeReceipt(ctx, tk.TicketID); dErr != nil {
		b.nackWakeWithAlert(ctx, taskID, tk, leaseOwner, dErr.Error(), 3000)
		return
	} else if delivered {
		if receipt.HasExplicitSet {
			_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, receipt.ConsumedMsgIDs, receipt.ConsumedFeedSeqs, receipt.RequeueRemaining)
		} else {
			_ = b.AckWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, true)
		}
		return
	}

	task, err := b.server.store.GetTask(ctx, taskID)
	if errors.Is(err, store.ErrNotFound) {
		b.SyncTaskFromStore(ctx, taskID)
		_ = b.AckWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, false)
		return
	}
	if err != nil {
		b.nackWakeWithAlert(ctx, taskID, tk, leaseOwner, err.Error(), 5000)
		return
	}
	if task.ArchivedAt != nil || task.State == protocol.TaskStateCancelled {
		b.SyncTaskFromStore(ctx, taskID)
		_ = b.AckWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, false)
		return
	}

	// Strictly read-only per-ticket inspection (zero state mutation on busd!).
	inspected, iErr := b.InspectWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq)
	if iErr != nil {
		var apiErr *busAPIError
		if errors.As(iErr, &apiErr) && (apiErr.StatusCode == http.StatusConflict || apiErr.StatusCode == http.StatusNotFound) {
			return
		}
		b.nackWakeWithAlert(ctx, taskID, tk, leaseOwner, iErr.Error(), 3000)
		return
	}

	// Classify ticket messages:
	// - terminal pending_input:* mirrors -> cleanupMsgIDs (mark read on ack)
	// - non-terminal pending_input:* mirrors / already no_wake messages -> skip without consuming
	// - Hop-TTL >= maxAutoWakeHops -> blockedMsgs (suppress_wake=true while keeping state='unread')
	// - remaining direct messages -> allowedMsgs
	ticketMsgIDs := make([]string, 0, len(inspected.Messages))
	for _, m := range inspected.Messages {
		if extractPendingInputIDFromMeta(m.Meta) == "" {
			ticketMsgIDs = append(ticketMsgIDs, m.MsgID)
		}
	}
	injectedAckModes, _ := b.server.store.FindBusInjectedMsgAckModes(ctx, taskID, ticketMsgIDs)

	allowedMsgs := make([]busDirectMessage, 0, len(inspected.Messages))
	blockedMsgs := make([]busDirectMessage, 0)
	cleanupMsgIDs := make([]string, 0)
	msgByID := make(map[string]busDirectMessage, len(inspected.Messages))
	for _, m := range inspected.Messages {
		if pendingID := extractPendingInputIDFromMeta(m.Meta); pendingID != "" {
			if _, terminal, _, pErr := b.server.store.InspectPendingInputForHook(ctx, taskID, pendingID, ""); pErr == nil && terminal {
				cleanupMsgIDs = append(cleanupMsgIDs, m.MsgID)
			}
			continue
		}
		if injectedAckModes[m.MsgID] == "ack" {
			cleanupMsgIDs = append(cleanupMsgIDs, m.MsgID)
			continue
		}
		if injectedAckModes[m.MsgID] == "suppress_wake" || isNoWakeMetaRaw(m.Meta) {
			continue
		}
		env, hasEnv := parseBusMessageEnvelope(m.Meta)
		if hasEnv && env.AutoHopCount >= maxAutoWakeHops {
			blockedMsgs = append(blockedMsgs, m)
			continue
		}
		allowedMsgs = append(allowedMsgs, m)
		msgByID[m.MsgID] = m
	}
	if len(blockedMsgs) > 0 {
		senders := make([]string, 0, len(blockedMsgs))
		blockedIDs := make([]string, 0, len(blockedMsgs))
		blockedTrace := ""
		maxBlockedHop := maxAutoWakeHops
		for _, bm := range blockedMsgs {
			senders = append(senders, formatBusSenderLabel(bm.FromMailboxID, bm.Meta))
			blockedIDs = append(blockedIDs, bm.MsgID)
			if env, ok := parseBusMessageEnvelope(bm.Meta); ok {
				if env.AutoHopCount > maxBlockedHop {
					maxBlockedHop = env.AutoHopCount
				}
				if blockedTrace == "" && env.TraceID != "" {
					blockedTrace = env.TraceID
				}
			}
		}
		alertTitle := "自动唤醒跳数熔断（Hop-TTL）"
		alertSummary := fmt.Sprintf(
			"已拦截自动唤醒（auto_hop_count=%d >= 上限 %d，trace=%s），来源：%s。请人工介入核查或发送消息重置链路。",
			maxBlockedHop, maxAutoWakeHops, blockedTrace, strings.Join(senders, "; "),
		)
		if ev, aErr := b.server.store.RecordTaskBusAlert(ctx, taskID, "hop:"+taskID+":"+blockedMsgs[0].MsgID, alertTitle, alertSummary, map[string]any{
			"reason":       "hop_ttl_circuit_breaker",
			"ticketId":     tk.TicketID,
			"autoHopCount": maxBlockedHop,
			"maxHops":      maxAutoWakeHops,
			"traceId":      blockedTrace,
			"msgIds":       blockedIDs,
			"senders":      senders,
		}); aErr == nil && ev.Seq > 0 {
			b.server.broker.Broadcast(ev)
			b.server.mirrorHebi8ParticipatedEventsToBus(ctx, []protocol.EventRecord{ev})
		}
		// Mark blocked messages no_wake=true while keeping state='unread' so humans or manual
		// bus_read can inspect them, yet subsequent running->idle never re-tickets them in a loop.
		if _, sErr := b.SuppressMessagesWake(ctx, tk.MailboxID, blockedIDs); sErr != nil {
			b.nackWakeWithAlert(ctx, taskID, tk, leaseOwner, sErr.Error(), 3000)
			return
		}
		if len(allowedMsgs) == 0 && len(inspected.FeedItems) == 0 {
			// Physically block wakeup without calling followupTaskWithTrigger; only ack terminal pending_input cleanup IDs.
			_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, cleanupMsgIDs, nil, false)
			return
		}
	}
	inspected.Messages = allowedMsgs

	built := b.buildWakePromptReadOnly(tk, inspected)
	if !built.HasContent {
		// All items referenced by this ticket require no wake; only mark terminal pending_input cleanup IDs read.
		_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, cleanupMsgIDs, nil, false)
		return
	}

	// If an active attempt just started on this task while the wake ticket was in flight,
	// sync presence="running" and defer (defer_only=true, NEVER incrementing attempts or dead-lettering).
	if strings.TrimSpace(task.ActiveAttemptID) != "" {
		b.SyncTaskFromStore(ctx, taskID)
		_, _ = b.DeferWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, "task has active attempt", 3000)
		return
	}

	// Pre-check verification barrier before delivering; defer cleanly without burning DLQ attempts.
	if needsVerify, vErr := b.server.store.TaskNeedsVerification(ctx, taskID); vErr == nil && needsVerify {
		_, _ = b.DeferWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, "task requires verification before wakeup", 10000)
		return
	}

	// Compute Hop-TTL & trace lineage strictly from messages actually included in this prompt.
	maxAllowedHop := 0
	hasHumanMsg := false
	traceID := ""
	for _, mid := range built.IncludedMsgIDs {
		m, ok := msgByID[mid]
		if !ok {
			continue
		}
		if env, hasEnv := parseBusMessageEnvelope(m.Meta); hasEnv {
			if env.Tier == "human" || env.AutoHopCount == 0 {
				hasHumanMsg = true
			} else if env.AutoHopCount > maxAllowedHop {
				maxAllowedHop = env.AutoHopCount
			}
			if strings.TrimSpace(env.TraceID) != "" {
				traceID = strings.TrimSpace(env.TraceID)
			}
		}
	}
	nextHop := maxAllowedHop
	if hasHumanMsg {
		nextHop = 0
	}

	consumedMsgIDs := make([]string, 0, len(built.IncludedMsgIDs)+len(cleanupMsgIDs))
	seenConsumed := make(map[string]struct{}, len(built.IncludedMsgIDs)+len(cleanupMsgIDs))
	for _, id := range built.IncludedMsgIDs {
		if _, dup := seenConsumed[id]; !dup {
			seenConsumed[id] = struct{}{}
			consumedMsgIDs = append(consumedMsgIDs, id)
		}
	}
	for _, id := range cleanupMsgIDs {
		if _, dup := seenConsumed[id]; !dup {
			seenConsumed[id] = struct{}{}
			consumedMsgIDs = append(consumedMsgIDs, id)
		}
	}

	extraPayload := map[string]any{
		"busWakeTicketId":               tk.TicketID,
		"busWakeReason":                 tk.Reason,
		"busWakeAutoHopCount":           nextHop,
		"busWakeConsumedMsgIds":         consumedMsgIDs,
		"busWakeConsumedFeedSeqs":       built.IncludedFeedSeqs,
		"busWakeHasExplicitSet":         true,
		"busWakeRequeueRemaining":       built.HasOverflow,
		"busWakeRequireIdleUncancelled": true,
	}
	if traceID != "" {
		extraPayload["busWakeTraceId"] = traceID
	}
	triggerKind := protocol.TriggerFollowup
	if len(built.ChildResults) > 0 {
		extraPayload["childResults"] = built.ChildResults
		extraPayload["childResult"] = built.ChildResults[len(built.ChildResults)-1]
		if built.OnlyChildReceipts {
			triggerKind = protocol.TriggerChildResult
		}
	}

	_, status, code, fErr := b.server.followupTaskWithTrigger(
		ctx,
		taskID,
		protocol.FollowupTaskRequest{
			Message: built.Prompt,
			Mode:    protocol.FollowupModeQueue,
		},
		triggerKind,
		protocol.ActorSystem,
		"bus:"+tk.Reason,
		extraPayload,
		nil,
	)
	if fErr != nil {
		if status == http.StatusNotFound || code == "ERR_TASK_NOT_FOUND" || code == "ERR_TASK_ARCHIVED" {
			b.SyncTaskFromStore(ctx, taskID)
			_ = b.AckWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, false)
			return
		}
		if code == "ERR_TASK_BUSY" {
			b.SyncTaskFromStore(ctx, taskID)
			_, _ = b.DeferWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, fErr.Error(), 3000)
			return
		}
		if code == "ERR_TASK_CANCELLED" {
			b.SyncTaskFromStore(ctx, taskID)
			_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, cleanupMsgIDs, nil, false)
			return
		}
		if code == "ERR_VERIFICATION_REQUIRED" {
			_, _ = b.DeferWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, fErr.Error(), 10000)
			return
		}
		// Direct messages remain unread and feed cursors/consumed items remain untouched on NackWake!
		b.nackWakeWithAlert(ctx, taskID, tk, leaseOwner, fErr.Error(), 5000)
		return
	}

	// Only AFTER followupTaskWithTrigger has durably committed to Orbit Store:
	// atomically ack the ticket AND consume ONLY the exact subset included in this prompt
	// (plus terminal pending_input cleanup IDs), requeuing any 8000-rune overflow tail cleanly.
	_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, consumedMsgIDs, built.IncludedFeedSeqs, built.HasOverflow)
}

type spawnMailboxConfig struct {
	Title              string
	Goal               string
	Adapter            protocol.Adapter
	Config             map[string]string
	MachineID          string
	PartID             string
	LocationID         string
	RequiredCapability string
	UseWorktree        *bool
	Tags               []string
	DelegatedByTaskID  string
	NotifyUpstream     bool
}

func extractSpawnConfigFromMeta(raw json.RawMessage) spawnMailboxConfig {
	cfg := spawnMailboxConfig{Config: map[string]string{}}
	if len(raw) == 0 {
		return cfg
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil || root == nil {
		return cfg
	}
	applyMap := func(m map[string]any) {
		if m == nil {
			return
		}
		str := func(keys ...string) string {
			for _, k := range keys {
				if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
					return strings.TrimSpace(v)
				}
			}
			return ""
		}
		if v := str("title"); v != "" {
			cfg.Title = v
		}
		if v := str("goal"); v != "" {
			cfg.Goal = v
		}
		if v := str("adapter"); v != "" {
			cfg.Adapter = protocol.Adapter(v)
		}
		if v := str("model"); v != "" {
			cfg.Config["model"] = v
		}
		if v := str("effort", "thought_level", "thoughtLevel"); v != "" {
			cfg.Config["thought_level"] = v
		}
		if v := str("mode"); v != "" {
			cfg.Config["mode"] = v
		}
		if cm, ok := m["config"].(map[string]any); ok {
			for k, val := range cm {
				if s, ok := val.(string); ok && strings.TrimSpace(s) != "" {
					cfg.Config[k] = strings.TrimSpace(s)
				}
			}
		}
		if v := str("machine_id", "machineId"); v != "" {
			cfg.MachineID = v
		}
		if v := str("part_id", "partId"); v != "" {
			cfg.PartID = v
		}
		if v := str("location_id", "locationId"); v != "" {
			cfg.LocationID = v
		}
		if v := str("required_capability", "requiredCapability"); v != "" {
			cfg.RequiredCapability = v
		}
		for _, k := range []string{"use_worktree", "useWorktree"} {
			if b, ok := m[k].(bool); ok {
				v := b
				cfg.UseWorktree = &v
			}
		}
		if rawTags, ok := m["tags"].([]any); ok {
			tags := make([]string, 0, len(rawTags))
			for _, item := range rawTags {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					tags = append(tags, strings.TrimSpace(s))
				}
			}
			if len(tags) > 0 {
				cfg.Tags = tags
			}
		}
		if v := str("delegated_by_task_id", "delegatedByTaskId"); v != "" {
			cfg.DelegatedByTaskID = v
		}
		for _, k := range []string{"notify_upstream", "notifyUpstream"} {
			if b, ok := m[k].(bool); ok {
				cfg.NotifyUpstream = b
			}
		}
	}
	applyMap(root)
	if nested, ok := root["spawn"].(map[string]any); ok {
		applyMap(nested)
	}
	return cfg
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	b := []byte(s[:maxBytes])
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}

func isPermanentSpawnTaskError(status int, code string) bool {
	if status == http.StatusForbidden || status == http.StatusNotFound || status == http.StatusBadRequest {
		return true
	}
	switch code {
	case "ERR_DEPLOY_FORBIDDEN", "ERR_PROJECT_NOT_FOUND", "ERR_INVALID_ADAPTER",
		"ERR_EMPTY_GOAL", "ERR_ROUTE_FAILED", "ERR_INVALID_INPUT", "ERR_YOLO_REQUIRES_CONFIRMATION":
		return true
	default:
		return false
	}
}

func (b *BusBridge) boundSpawnGoalWithBlob(ctx context.Context, fullGoal string) (string, error) {
	fullGoal = strings.TrimSpace(fullGoal)
	if len(fullGoal) <= maxSpawnGoalBytes {
		return fullGoal, nil
	}
	raw := []byte(fullGoal)
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])

	cfg := b.server.hubConfigSnapshot()
	destPath := filepath.Join(cfg.DataDir, "blobs", digest[0:2], digest[2:4], digest)
	if err := writeFileAtomic(destPath, raw, 0o644); err != nil {
		return "", fmt.Errorf("persist oversized spawn payload blob: %w", err)
	}
	if err := b.server.store.PutBlobRecord(ctx, digest, int64(len(raw)), destPath); err != nil {
		return "", fmt.Errorf("record oversized spawn payload blob: %w", err)
	}

	trailer := fmt.Sprintf(
		"\n\n[Truncated at 64 KiB; full untruncated payload (%d bytes) saved to %s (blob sha256=%s, endpoint=/api/blobs/%s). Read the full file before executing tail instructions.]",
		len(raw), destPath, digest, digest,
	)
	prefixBudget := maxSpawnGoalBytes - len(trailer)
	if prefixBudget < 256 {
		prefixBudget = 256
	}
	prefix := truncateUTF8Bytes(fullGoal, prefixBudget)
	return prefix + trailer, nil
}

func buildSpawnDirectMessageGoal(tk busWakeTicket, m busDirectMessage, spawnCfg spawnMailboxConfig) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[Bus Spawn · %s]", tk.Reason)
	if m.Priority == "urgent" || tk.Priority == "urgent" {
		sb.WriteString(" [URGENT]")
	}
	sb.WriteString("\n")
	fromLabel := formatBusSenderLabel(m.FromMailboxID, m.Meta)
	fmt.Fprintf(&sb, "From: %s (msg_id=%s)\n", fromLabel, m.MsgID)
	if explicitRef := formatExplicitClaimCheckHint(m.Meta); explicitRef != "" {
		fmt.Fprintf(&sb, "%s\n", explicitRef)
	}
	body := strings.TrimSpace(m.Body)
	if spawnCfg.Goal != "" && !strings.Contains(body, spawnCfg.Goal) {
		sb.WriteString("\n")
		sb.WriteString(strings.TrimSpace(spawnCfg.Goal))
		if body != "" {
			sb.WriteString("\n\n")
			sb.WriteString(body)
		}
	} else if body != "" {
		sb.WriteString("\n")
		sb.WriteString(body)
	}
	return strings.TrimSpace(sb.String())
}

func buildSpawnFeedItemGoal(tk busWakeTicket, item busFeedItem) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[Bus Spawn · %s]\n", tk.Reason)
	fmt.Fprintf(&sb, "[%s][%s] %s\n", item.TopicID, item.Severity, strings.TrimSpace(item.Title))
	if sum := strings.TrimSpace(item.Summary); sum != "" {
		sb.WriteString("\n")
		sb.WriteString(sum)
		sb.WriteString("\n")
	}
	if u := strings.TrimSpace(item.URL); u != "" {
		fmt.Fprintf(&sb, "\nURL: %s\n", u)
	}
	return strings.TrimSpace(sb.String())
}

func (b *BusBridge) processSpawnWakeTicket(ctx context.Context, leaseOwner string, tk busWakeTicket, projectID string) {
	unlockMailbox := b.lockTaskMailbox("spawn:" + projectID)
	defer unlockMailbox()

	// Legacy whole-ticket crash-recovery guard (per-item spawn now uses tasks.idempotency_key).
	if receipt, delivered, dErr := b.server.store.GetBusWakeReceipt(ctx, tk.TicketID); dErr != nil {
		_, _ = b.NackWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, dErr.Error(), 3000)
		return
	} else if delivered {
		if receipt.HasExplicitSet {
			_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, receipt.ConsumedMsgIDs, receipt.ConsumedFeedSeqs, receipt.RequeueRemaining)
		} else {
			_ = b.AckWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, true)
		}
		return
	}

	if projectID == protocol.PAProjectID {
		_ = b.AckWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, true)
		return
	}

	inspected, iErr := b.InspectWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq)
	if iErr != nil {
		var apiErr *busAPIError
		if errors.As(iErr, &apiErr) && (apiErr.StatusCode == http.StatusConflict || apiErr.StatusCode == http.StatusNotFound) {
			return
		}
		_, _ = b.NackWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, iErr.Error(), 3000)
		return
	}

	validMsgs := make([]busDirectMessage, 0, len(inspected.Messages))
	for _, m := range inspected.Messages {
		if extractPendingInputIDFromMeta(m.Meta) != "" || isNoWakeMetaRaw(m.Meta) {
			continue
		}
		validMsgs = append(validMsgs, m)
	}
	feedItems := inspected.FeedItems

	if len(validMsgs) == 0 && len(feedItems) == 0 {
		// Fallback only when a synthetic ticket carries Summary with no msg_ids/feed_seqs.
		if len(tk.MsgIDs) > 0 || len(tk.FeedSeqs) > 0 || strings.TrimSpace(tk.Summary) == "" {
			_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, nil, nil, false)
			return
		}
		goal, gErr := b.boundSpawnGoalWithBlob(ctx, fmt.Sprintf("[Bus Spawn · %s]\n\n%s", tk.Reason, strings.TrimSpace(tk.Summary)))
		if gErr != nil {
			_, _ = b.NackWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, gErr.Error(), 5000)
			return
		}
		_, _, status, code, cErr := b.server.createTaskInternalFull(
			ctx,
			projectID,
			protocol.CreateTaskRequest{
				Goal:           goal,
				IdempotencyKey: "bus_wake:" + tk.TicketID,
			},
			protocol.ActorSystem,
			"bus:spawn:"+tk.Reason,
			"",
			nil,
			nil,
			nil,
		)
		if cErr != nil && !isPermanentSpawnTaskError(status, code) {
			_, _ = b.NackWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, cErr.Error(), 5000)
			return
		}
		_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, nil, nil, false)
		return
	}

	var (
		consumedMsgIDs   []string
		consumedFeedSeqs []int64
	)
	handleTransient := func(errMsg string) {
		if len(consumedMsgIDs) > 0 || len(consumedFeedSeqs) > 0 {
			// Atomically consume already-spawned items and requeue only the remaining unconsumed tail.
			_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, consumedMsgIDs, consumedFeedSeqs, true)
			return
		}
		_, _ = b.NackWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, errMsg, 5000)
	}

	for _, m := range validMsgs {
		spawnCfg := extractSpawnConfigFromMeta(m.Meta)
		// Hard guard: scheduled/event spawn:<projectId> can NEVER bypass human deploy approval via ssh_deploy.
		// Reject only this illegal message and continue processing remaining valid items in the same ticket.
		if spawnCfg.Adapter == protocol.AdapterSSHDeploy {
			log.Printf("hub bus: rejected spawn:%s msg %s in ticket %s attempting ssh_deploy", projectID, m.MsgID, tk.TicketID)
			consumedMsgIDs = append(consumedMsgIDs, m.MsgID)
			continue
		}

		goal, gErr := b.boundSpawnGoalWithBlob(ctx, buildSpawnDirectMessageGoal(tk, m, spawnCfg))
		if gErr != nil {
			handleTransient(gErr.Error())
			return
		}
		createReq := protocol.CreateTaskRequest{
			Title:              spawnCfg.Title,
			Goal:               goal,
			Tags:               spawnCfg.Tags,
			DelegatedByTaskID:  spawnCfg.DelegatedByTaskID,
			NotifyUpstream:     spawnCfg.NotifyUpstream,
			MachineID:          spawnCfg.MachineID,
			PartID:             spawnCfg.PartID,
			LocationID:         spawnCfg.LocationID,
			UseWorktree:        spawnCfg.UseWorktree,
			RequiredCapability: spawnCfg.RequiredCapability,
			Adapter:            spawnCfg.Adapter,
			Config:             spawnCfg.Config,
			IdempotencyKey:     fmt.Sprintf("bus_wake:%s:m:%s", tk.TicketID, m.MsgID),
		}
		_, _, status, code, cErr := b.server.createTaskInternalFull(
			ctx,
			projectID,
			createReq,
			protocol.ActorSystem,
			"bus:spawn:"+tk.Reason,
			"",
			nil,
			nil,
			nil,
		)
		if cErr != nil {
			if isPermanentSpawnTaskError(status, code) {
				log.Printf("hub bus: spawn:%s msg %s in ticket %s permanently rejected (%d %s): %v", projectID, m.MsgID, tk.TicketID, status, code, cErr)
				consumedMsgIDs = append(consumedMsgIDs, m.MsgID)
				continue
			}
			handleTransient(cErr.Error())
			return
		}
		consumedMsgIDs = append(consumedMsgIDs, m.MsgID)
	}

	for _, item := range feedItems {
		goal, gErr := b.boundSpawnGoalWithBlob(ctx, buildSpawnFeedItemGoal(tk, item))
		if gErr != nil {
			handleTransient(gErr.Error())
			return
		}
		createReq := protocol.CreateTaskRequest{
			Title:          strings.TrimSpace(item.Title),
			Goal:           goal,
			IdempotencyKey: fmt.Sprintf("bus_wake:%s:f:%d", tk.TicketID, item.ItemSeq),
		}
		_, _, status, code, cErr := b.server.createTaskInternalFull(
			ctx,
			projectID,
			createReq,
			protocol.ActorSystem,
			"bus:spawn:"+tk.Reason,
			"",
			nil,
			nil,
			nil,
		)
		if cErr != nil {
			if isPermanentSpawnTaskError(status, code) {
				log.Printf("hub bus: spawn:%s feed item %d in ticket %s permanently rejected (%d %s): %v", projectID, item.ItemSeq, tk.TicketID, status, code, cErr)
				consumedFeedSeqs = append(consumedFeedSeqs, item.ItemSeq)
				continue
			}
			handleTransient(cErr.Error())
			return
		}
		consumedFeedSeqs = append(consumedFeedSeqs, item.ItemSeq)
	}

	_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, consumedMsgIDs, consumedFeedSeqs, false)
}

type wakePromptBuildResult struct {
	Prompt            string
	IncludedMsgIDs    []string
	IncludedFeedSeqs  []int64
	ChildResults      []protocol.ChildResultMeta
	OnlyChildReceipts bool
	HasOverflow       bool
	HasContent        bool
}

func isOrdinaryChildReceiptBusMeta(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var doc struct {
		Kind string `json:"kind"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return false
	}
	return doc.Kind == "child_receipt" || doc.Kind == "child_barrier_receipt"
}

func isLegacyChildReceiptIdempKey(idempKey string) bool {
	k := strings.TrimSpace(idempKey)
	return strings.HasPrefix(k, "child_milestone_silent:") ||
		strings.HasPrefix(k, "child_receipt:") ||
		strings.HasPrefix(k, "child_barrier_receipt:")
}

func (s *Server) suppressOrdinaryChildReceiptsWakeOnCancel(ctx context.Context, taskID string) error {
	return s.suppressOrdinaryChildReceiptsWakeUpTo(ctx, taskID, true, 0)
}

func (s *Server) suppressOrdinaryChildReceiptsWakeUpTo(ctx context.Context, taskID string, suppressAll bool, maxCreatedAtMs int64) error {
	if s.bus == nil || !s.bus.Enabled() {
		return nil
	}
	if !suppressAll && maxCreatedAtMs <= 0 {
		return nil
	}
	if s.childReceiptLocks != nil {
		unlock := s.childReceiptLocks.Lock(taskID)
		defer unlock()
	}
	mb := taskMailboxID(taskID)
	var afterSeq int64
	const pageSize = 100
	var toSuppress []string
	for {
		peek, err := s.bus.PeekUnreadMessagesAfter(ctx, mb, pageSize, afterSeq)
		if err != nil {
			errLower := strings.ToLower(err.Error())
			if strings.Contains(errLower, "not_found") || strings.Contains(errLower, "not found") || strings.Contains(errLower, "(404)") || strings.Contains(errLower, "status 404") {
				return nil
			}
			return err
		}
		if len(peek.Messages) == 0 {
			break
		}
		for _, m := range peek.Messages {
			if m.Priority == "urgent" || isNoWakeMetaRaw(m.Meta) {
				continue
			}
			if !suppressAll && m.CreatedAt > maxCreatedAtMs {
				continue
			}
			if isOrdinaryChildReceiptBusMeta(m.Meta) || isLegacyChildReceiptIdempKey(m.IdempotencyKey) {
				toSuppress = append(toSuppress, m.MsgID)
			}
		}
		nextAfter := peek.Messages[len(peek.Messages)-1].MsgSeq
		if nextAfter <= afterSeq {
			break
		}
		afterSeq = nextAfter
	}
	if len(toSuppress) > 0 {
		if _, err := s.bus.SuppressMessagesWake(ctx, mb, toSuppress); err != nil {
			return err
		}
	}
	return nil
}

func formatChildReceiptRefBadge(rc protocol.ChildResultMeta) string {
	switch rc.ReviewGateState {
	case "approved":
		return fmt.Sprintf(" [Review Gate: CONVERGED by %s (round %d) · 待主线程终验]", rc.ReviewerTaskID, rc.ReviewRound)
	case "escalated":
		if strings.TrimSpace(rc.ArbiterTaskID) != "" {
			ruling := strings.TrimSpace(rc.ArbiterRuling)
			if ruling == "" {
				ruling = "split"
			}
			return fmt.Sprintf(" [Review Gate: ESCALATED (round %d) · ARBITRATED by %s (%s)]", rc.ReviewRound, strings.TrimSpace(rc.ArbiterTaskID), ruling)
		}
		return fmt.Sprintf(" [Review Gate: ESCALATED after %d round(s)]", rc.ReviewRound)
	default:
		return ""
	}
}

func formatChildReceiptWakeEntry(m busDirectMessage) (string, []protocol.ChildResultMeta, bool) {
	msgID := m.MsgID
	rawMeta := m.Meta
	if len(rawMeta) == 0 {
		if isLegacyChildReceiptIdempKey(m.IdempotencyKey) {
			childID, _ := parseTaskMailboxID(m.FromMailboxID)
			if childID == "" {
				childID = strings.TrimSpace(m.FromMailboxID)
			}
			rc := protocol.ChildResultMeta{
				ChildTaskID: childID,
				ChildTitle:  childID,
				ChildState:  protocol.AttemptSucceeded,
				MsgID:       msgID,
			}
			entry := fmt.Sprintf("- [子会话回执] %s (%s) | state=%s | msg_id=%s [正文未自动注入: 调 bus_read(msg_id=%q) 按需取回正文]\n",
				rc.ChildTitle, rc.ChildTaskID, rc.ChildState, msgID, msgID)
			return entry, []protocol.ChildResultMeta{rc}, true
		}
		return "", nil, false
	}
	var doc struct {
		Kind         string                    `json:"kind"`
		ChildReceipt *protocol.ChildResultMeta `json:"child_receipt"`
		Barrier      *struct {
			BarrierGroup string                     `json:"barrier_group"`
			ShortCircuit bool                       `json:"short_circuit"`
			TotalCount   int                        `json:"total_count"`
			InFlight     int                        `json:"in_flight_count"`
			ChildResults []protocol.ChildResultMeta `json:"child_results"`
		} `json:"child_barrier_receipt"`
	}
	if err := json.Unmarshal(rawMeta, &doc); err != nil {
		return "", nil, false
	}
	if doc.Kind == "child_receipt" && doc.ChildReceipt != nil {
		rc := *doc.ChildReceipt
		rc.MsgID = msgID
		rolePart := ""
		if strings.TrimSpace(rc.ChildRole) != "" {
			rolePart = " | role=" + strings.TrimSpace(rc.ChildRole)
		}
		refParts := []string{"msg_id=" + msgID}
		if rc.ChildAttemptID != "" {
			refParts = append(refParts, "child_attempt_id="+rc.ChildAttemptID)
		}
		if rc.DeliveryID != "" {
			refParts = append(refParts, "delivery_id="+rc.DeliveryID)
		}
		if len(rc.BoundaryViolations) > 0 {
			refParts = append(refParts, fmt.Sprintf("boundary_violations=%d", len(rc.BoundaryViolations)))
		}
		entry := fmt.Sprintf(
			"- [子会话回执] %s (%s%s)%s | state=%s | %s [正文未自动注入: 调 bus_read(msg_id=%q) 按需取回正文]\n",
			rc.ChildTitle, rc.ChildTaskID, rolePart, formatChildReceiptRefBadge(rc), rc.ChildState, strings.Join(refParts, ", "), msgID,
		)
		return entry, []protocol.ChildResultMeta{rc}, true
	}
	if doc.Kind == "child_barrier_receipt" && doc.Barrier != nil && len(doc.Barrier.ChildResults) > 0 {
		var b strings.Builder
		modeLabel := "已收敛"
		if doc.Barrier.ShortCircuit {
			modeLabel = "失败/异常短路"
		}
		fmt.Fprintf(&b, "- [并行子会话批次回执 · %s] barrier=%s | msg_id=%s [正文未自动注入: 调 bus_read(msg_id=%q) 按需取回正文]\n",
			modeLabel, doc.Barrier.BarrierGroup, msgID, msgID)
		outMetas := make([]protocol.ChildResultMeta, 0, len(doc.Barrier.ChildResults))
		for _, item := range doc.Barrier.ChildResults {
			rc := item
			rc.MsgID = msgID
			outMetas = append(outMetas, rc)
			rolePart := ""
			if strings.TrimSpace(rc.ChildRole) != "" {
				rolePart = " | role=" + strings.TrimSpace(rc.ChildRole)
			}
			refParts := []string{}
			if rc.ChildAttemptID != "" {
				refParts = append(refParts, "child_attempt_id="+rc.ChildAttemptID)
			}
			if rc.DeliveryID != "" {
				refParts = append(refParts, "delivery_id="+rc.DeliveryID)
			}
			if len(rc.BoundaryViolations) > 0 {
				refParts = append(refParts, fmt.Sprintf("boundary_violations=%d", len(rc.BoundaryViolations)))
			}
			refSuffix := ""
			if len(refParts) > 0 {
				refSuffix = " | " + strings.Join(refParts, ", ")
			}
			fmt.Fprintf(&b, "  · %s (%s%s)%s | state=%s%s\n",
				rc.ChildTitle, rc.ChildTaskID, rolePart, formatChildReceiptRefBadge(rc), rc.ChildState, refSuffix)
		}
		return b.String(), outMetas, true
	}
	if isLegacyChildReceiptIdempKey(m.IdempotencyKey) {
		childID, _ := parseTaskMailboxID(m.FromMailboxID)
		if childID == "" {
			childID = strings.TrimSpace(m.FromMailboxID)
		}
		title := childID
		if env, ok := parseBusMessageEnvelope(rawMeta); ok && strings.TrimSpace(env.SenderTitle) != "" {
			title = strings.TrimSpace(env.SenderTitle)
		}
		rc := protocol.ChildResultMeta{
			ChildTaskID: childID,
			ChildTitle:  title,
			ChildState:  protocol.AttemptSucceeded,
			MsgID:       msgID,
		}
		entry := fmt.Sprintf("- [子会话回执] %s (%s) | state=%s | msg_id=%s [正文未自动注入: 调 bus_read(msg_id=%q) 按需取回正文]\n",
			rc.ChildTitle, rc.ChildTaskID, rc.ChildState, msgID, msgID)
		return entry, []protocol.ChildResultMeta{rc}, true
	}
	return "", nil, false
}

func formatClaimCheckTrailer(msgID string, totalRunes int, pointer string) string {
	if strings.TrimSpace(pointer) != "" {
		return fmt.Sprintf("[Claim Check · 原文共 %d 字未丢失: 调 bus_read(msg_id=%q) 取回全文，关联指针=%s]", totalRunes, msgID, strings.TrimSpace(pointer))
	}
	return fmt.Sprintf("[Claim Check · 原文共 %d 字未丢失: 调 bus_read(msg_id=%q) 取回全文]", totalRunes, msgID)
}

func (b *BusBridge) buildWakePromptReadOnly(
	tk busWakeTicket,
	inspected busInspectWakeResponse,
) wakePromptBuildResult {
	validMsgs := make([]busDirectMessage, 0, len(inspected.Messages))
	for _, m := range inspected.Messages {
		// pending_input:* mirrors exist solely so a RUNNING turn can discover queued user
		// inputs via hook-check/bus_read; no_wake messages are silent broadcasts or Hop-TTL suppressed.
		// Never wake a task from either.
		if extractPendingInputIDFromMeta(m.Meta) != "" || isNoWakeMetaRaw(m.Meta) {
			continue
		}
		validMsgs = append(validMsgs, m)
	}

	feedItems := inspected.FeedItems
	if len(validMsgs) == 0 && len(feedItems) == 0 {
		// If this ticket originally carried msg_ids or feed_seqs (including timer tickets whose
		// direct message was already read mid-turn, or tickets containing only pending_input mirrors),
		// NEVER fall back to tk.Summary.
		if len(tk.MsgIDs) > 0 || len(tk.FeedSeqs) > 0 || strings.TrimSpace(tk.Summary) == "" {
			return wakePromptBuildResult{}
		}
	}

	const overflowNoticeReserve = 120

	var sb strings.Builder
	fmt.Fprintf(&sb, "[Bus Wakeup · %s]", tk.Reason)
	if tk.Priority == "urgent" {
		sb.WriteString(" [URGENT]")
	}
	sb.WriteString("\n")
	usedRunes := len([]rune(sb.String()))

	var (
		includedMsgIDs       []string
		includedFeedSeqs     []int64
		includedChildResults []protocol.ChildResultMeta
		allMsgsAreChildRcpts = true
		hasOverflow          bool
	)

	if len(validMsgs) > 0 {
		sectionHdr := "\nDirect messages:\n"
		sb.WriteString(sectionHdr)
		usedRunes += len([]rune(sectionHdr))

		for idx, m := range validMsgs {
			if rcEntry, rcMetas, isRc := formatChildReceiptWakeEntry(m); isRc {
				entryRunes := len([]rune(rcEntry))
				remainingCount := len(validMsgs) - idx - 1
				tailReserve := 0
				if remainingCount > 0 || len(feedItems) > 0 {
					tailReserve = overflowNoticeReserve
				}
				if len(includedMsgIDs) > 0 && usedRunes+entryRunes > maxWakeTicketTotalRunes-tailReserve {
					hasOverflow = true
					notice := fmt.Sprintf("- [另有 %d 条未读消息超出本次预算，将由下一张唤醒票继续投递或调 bus_read 查看]\n", len(validMsgs)-idx)
					if usedRunes+len([]rune(notice)) <= maxWakeTicketTotalRunes {
						sb.WriteString(notice)
						usedRunes += len([]rune(notice))
					}
					break
				}
				sb.WriteString(rcEntry)
				usedRunes += entryRunes
				includedMsgIDs = append(includedMsgIDs, m.MsgID)
				includedChildResults = append(includedChildResults, rcMetas...)
				continue
			}
			allMsgsAreChildRcpts = false
			fromLabel := formatBusSenderLabel(m.FromMailboxID, m.Meta)
			prioTag := ""
			if m.Priority == "urgent" {
				prioTag = " [urgent]"
			}
			pointer := formatBusClaimCheckPointer(m.Meta)
			fullBody := strings.TrimSpace(m.Body)
			bodyRunes := []rune(fullBody)
			totalBodyRunes := len(bodyRunes)

			// Reserve budget so subsequent messages still get compact Claim Check entries.
			remainingCount := len(validMsgs) - idx - 1
			reserve := remainingCount * 220
			if len(feedItems) > 0 {
				reserve += 400
			}
			avail := maxWakeTicketTotalRunes - usedRunes - reserve

			prefix := fmt.Sprintf("- from %s%s (msg_id=%s): ", fromLabel, prioTag, m.MsgID)
			prefixRunes := len([]rune(prefix))
			claimTrailer := formatClaimCheckTrailer(m.MsgID, totalBodyRunes, pointer)
			trailerRunes := len([]rune(claimTrailer))

			var entry string
			inlineCap := maxWakeMessageInlineRunes
			if avail-prefixRunes-trailerRunes-16 < inlineCap {
				inlineCap = avail - prefixRunes - trailerRunes - 16
			}
			if totalBodyRunes <= maxWakeMessageInlineRunes && prefixRunes+totalBodyRunes+len([]rune(pointer))+32 <= avail {
				if explicitRef := formatExplicitClaimCheckHint(m.Meta); explicitRef != "" {
					entry = fmt.Sprintf("%s%s [%s]\n", prefix, fullBody, explicitRef)
				} else {
					entry = fmt.Sprintf("%s%s\n", prefix, fullBody)
				}
			} else if inlineCap >= 120 {
				if inlineCap > totalBodyRunes {
					inlineCap = totalBodyRunes
				}
				preview := string(bodyRunes[:inlineCap])
				entry = fmt.Sprintf("%s%s…\n  %s\n", prefix, strings.TrimSpace(preview), claimTrailer)
			} else {
				entry = fmt.Sprintf("%s%s\n", prefix, claimTrailer)
			}
			entryRunes := len([]rune(entry))

			tailReserve := 0
			if remainingCount > 0 || len(feedItems) > 0 {
				tailReserve = overflowNoticeReserve
			}
			if usedRunes+entryRunes > maxWakeTicketTotalRunes-tailReserve {
				compactEntry := fmt.Sprintf("%s%s\n", prefix, claimTrailer)
				compactRunes := len([]rune(compactEntry))
				if compactRunes < entryRunes && usedRunes+compactRunes <= maxWakeTicketTotalRunes-tailReserve {
					entry = compactEntry
					entryRunes = compactRunes
				} else if len(includedMsgIDs) == 0 {
					shortPrefix := fmt.Sprintf("- from %s%s (msg_id=%s): ", truncateBusPreview(fromLabel, 48), prioTag, m.MsgID)
					shortTrailer := formatClaimCheckTrailer(m.MsgID, totalBodyRunes, truncateBusPreview(pointer, 96))
					entry = fmt.Sprintf("%s%s\n", shortPrefix, shortTrailer)
					entryRunes = len([]rune(entry))
				} else {
					// Budget exhausted: stop here and leave remaining validMsgs unconsumed for the next wake ticket!
					hasOverflow = true
					notice := fmt.Sprintf("- [另有 %d 条未读消息超出本次预算，将由下一张唤醒票继续投递或调 bus_read 查看]\n", len(validMsgs)-idx)
					if usedRunes+len([]rune(notice)) <= maxWakeTicketTotalRunes {
						sb.WriteString(notice)
						usedRunes += len([]rune(notice))
					}
					break
				}
			}
			sb.WriteString(entry)
			usedRunes += entryRunes
			includedMsgIDs = append(includedMsgIDs, m.MsgID)
		}
	}

	if len(feedItems) > 0 {
		sectionHdr := "\nSubscribed feed alerts:\n"
		hdrRunes := len([]rune(sectionHdr))
		sectionWritten := false
		for idx, item := range feedItems {
			var lineSB strings.Builder
			fmt.Fprintf(&lineSB, "- [%s][%s] %s", item.TopicID, item.Severity, strings.TrimSpace(item.Title))
			if sum := strings.TrimSpace(item.Summary); sum != "" {
				fmt.Fprintf(&lineSB, " — %s", truncateBusPreview(sum, 240))
			}
			if u := strings.TrimSpace(item.URL); u != "" {
				fmt.Fprintf(&lineSB, " (%s)", u)
			}
			lineSB.WriteString("\n")
			line := lineSB.String()
			lineRunes := len([]rune(line))

			needHdr := 0
			if !sectionWritten {
				needHdr = hdrRunes
			}
			tailReserve := 0
			if idx < len(feedItems)-1 {
				tailReserve = overflowNoticeReserve
			}
			if usedRunes+needHdr+lineRunes > maxWakeTicketTotalRunes-tailReserve {
				if len(includedMsgIDs) == 0 && len(includedFeedSeqs) == 0 {
					shortLine := fmt.Sprintf("- [%s][%s] %s\n", item.TopicID, item.Severity, truncateBusPreview(strings.TrimSpace(item.Title), 120))
					if !sectionWritten {
						sb.WriteString(sectionHdr)
						usedRunes += hdrRunes
						sectionWritten = true
					}
					sb.WriteString(shortLine)
					usedRunes += len([]rune(shortLine))
					includedFeedSeqs = append(includedFeedSeqs, item.ItemSeq)
					continue
				}
				hasOverflow = true
				notice := fmt.Sprintf("- [Claim Check · 另有 %d 条订阅动态超出预算，将由下一张票投递或调 bus_news 查看]\n", len(feedItems)-idx)
				if sectionWritten && usedRunes+len([]rune(notice)) <= maxWakeTicketTotalRunes {
					sb.WriteString(notice)
					usedRunes += len([]rune(notice))
				} else if !sectionWritten && usedRunes+hdrRunes+len([]rune(notice)) <= maxWakeTicketTotalRunes {
					sb.WriteString(sectionHdr)
					sb.WriteString(notice)
					usedRunes += hdrRunes + len([]rune(notice))
				}
				break
			}
			if !sectionWritten {
				sb.WriteString(sectionHdr)
				usedRunes += hdrRunes
				sectionWritten = true
			}
			sb.WriteString(line)
			usedRunes += lineRunes
			includedFeedSeqs = append(includedFeedSeqs, item.ItemSeq)
		}
	}

	if len(validMsgs) == 0 && len(feedItems) == 0 && strings.TrimSpace(tk.Summary) != "" {
		sb.WriteString("\n" + truncateBusPreview(strings.TrimSpace(tk.Summary), maxWakeMessageInlineRunes) + "\n")
	}

	out := strings.TrimSpace(sb.String())
	if r := []rune(out); len(r) > maxWakeTicketTotalRunes {
		out = string(r[:maxWakeTicketTotalRunes])
	}
	return wakePromptBuildResult{
		Prompt:            out,
		IncludedMsgIDs:    includedMsgIDs,
		IncludedFeedSeqs:  includedFeedSeqs,
		ChildResults:      includedChildResults,
		OnlyChildReceipts: allMsgsAreChildRcpts && len(includedMsgIDs) > 0 && len(includedFeedSeqs) == 0,
		HasOverflow:       hasOverflow,
		HasContent:        true,
	}
}

func extractPendingInputIDFromMeta(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		return ""
	}
	if v, ok := meta["pending_input_id"].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func isNoWakeMetaRaw(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		return false
	}
	v, ok := meta["no_wake"].(bool)
	return ok && v
}

func parseBusMessageEnvelope(raw json.RawMessage) (*busMessageEnvelope, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var wrapper struct {
		Envelope *busMessageEnvelope `json:"envelope"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil || wrapper.Envelope == nil {
		return nil, false
	}
	return wrapper.Envelope, true
}

func mergeAuthoritativeBusMeta(callerMeta json.RawMessage, env busMessageEnvelope, claimCheck map[string]any, extra map[string]any) json.RawMessage {
	obj := map[string]any{}
	if len(callerMeta) > 0 {
		_ = json.Unmarshal(callerMeta, &obj)
	}
	if obj == nil {
		obj = map[string]any{}
	}
	for k, v := range extra {
		obj[k] = v
	}
	if len(claimCheck) > 0 {
		obj["claim_check"] = claimCheck
	}
	// Unconditionally overwrite "envelope" so callers can NEVER forge sender identity, project, role, tier, or hop count.
	obj["envelope"] = env
	raw, err := json.Marshal(obj)
	if err != nil {
		return json.RawMessage("{}")
	}
	return raw
}

func (s *Server) resolveBusProjectName(ctx context.Context, projectID string) string {
	switch projectID {
	case protocol.PAProjectID:
		return "Hebi8"
	case protocol.ScratchProjectID:
		return "Chat"
	}
	if proj, err := s.store.GetProject(ctx, projectID); err == nil && strings.TrimSpace(proj.DisplayName) != "" {
		return strings.TrimSpace(proj.DisplayName)
	}
	return projectID
}

func (s *Server) buildAuthoritativeTaskEnvelope(ctx context.Context, task protocol.TaskSummary, incrementHop bool) busMessageEnvelope {
	tier := "top_session"
	switch {
	case task.ProjectID == protocol.PAProjectID:
		tier = "hebi8"
	case strings.TrimSpace(task.ParentTaskID) != "":
		tier = "leaf_worker"
	}
	hop := 0
	traceID := ""
	if bctx, err := s.store.GetTaskBusContext(ctx, task.TaskID); err == nil {
		hop = bctx.AutoHopCount
		traceID = strings.TrimSpace(bctx.TraceID)
	}
	if incrementHop {
		hop++
	}
	if traceID == "" {
		traceID = ulid.Make().String()
	}
	title := strings.TrimSpace(task.Title)
	if title == "" {
		title = strings.TrimSpace(strings.Split(task.Goal, "\n")[0])
	}
	return busMessageEnvelope{
		ProjectID:        task.ProjectID,
		ProjectName:      s.resolveBusProjectName(ctx, task.ProjectID),
		SenderTaskID:     task.TaskID,
		SenderTitle:      title,
		SenderRole:       strings.TrimSpace(task.DelegatedRole),
		ParentTaskID:     strings.TrimSpace(task.ParentTaskID),
		Tier:             tier,
		Tags:             task.Tags,
		LatestDeliveryID: strings.TrimSpace(task.LatestDeliveryID),
		TraceID:          traceID,
		AutoHopCount:     hop,
	}
}

func (s *Server) buildAuthoritativeActorEnvelope(actorKind protocol.ActorKind) busMessageEnvelope {
	tier := "human"
	switch actorKind {
	case protocol.ActorPA:
		tier = "hebi8"
	case protocol.ActorSystem, protocol.ActorRunner:
		tier = "system"
	case protocol.ActorAgent:
		tier = "top_session"
	}
	return busMessageEnvelope{
		Tier:         tier,
		TraceID:      ulid.Make().String(),
		AutoHopCount: 0,
	}
}

func formatBusSenderLabel(fromMailboxID string, raw json.RawMessage) string {
	base := strings.TrimSpace(fromMailboxID)
	if base == "" {
		base = "unknown"
	}
	env, ok := parseBusMessageEnvelope(raw)
	if !ok {
		return base
	}
	var headParts []string
	projLabel := strings.TrimSpace(env.ProjectName)
	if projLabel == "" {
		projLabel = strings.TrimSpace(env.ProjectID)
	}
	if projLabel == "" && env.Tier != "" {
		projLabel = env.Tier
	}
	if projLabel != "" {
		headParts = append(headParts, projLabel)
	}
	if role := strings.TrimSpace(env.SenderRole); role != "" {
		headParts = append(headParts, "role="+role)
	} else if env.Tier == "leaf_worker" {
		headParts = append(headParts, "worker")
	}
	ctxText := strings.Join(headParts, " / ")
	if title := strings.TrimSpace(env.SenderTitle); title != "" {
		shortTitle := truncateBusPreview(title, 48)
		if ctxText != "" {
			ctxText += fmt.Sprintf(" · %q", shortTitle)
		} else {
			ctxText = fmt.Sprintf("%q", shortTitle)
		}
	}
	if ctxText == "" {
		return base
	}
	return fmt.Sprintf("%s [%s]", base, ctxText)
}

func parseBusClaimCheckMap(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var wrapper struct {
		ClaimCheck map[string]any `json:"claim_check"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil || len(wrapper.ClaimCheck) == 0 {
		return nil
	}
	return wrapper.ClaimCheck
}

func formatBusClaimCheckPointer(raw json.RawMessage) string {
	cc := parseBusClaimCheckMap(raw)
	var parts []string
	if cc != nil {
		for _, k := range []string{"delivery_id", "blob_sha256", "artifact_path", "ref", "uri", "attempt_ref"} {
			if v, ok := cc[k].(string); ok && strings.TrimSpace(v) != "" {
				parts = append(parts, k+"="+strings.TrimSpace(v))
			}
		}
	}
	if len(parts) == 0 {
		if env, ok := parseBusMessageEnvelope(raw); ok && env.SenderTaskID != "" {
			if env.LatestDeliveryID != "" {
				parts = append(parts, "delivery_id="+env.LatestDeliveryID)
			}
			parts = append(parts, "task=orbit://task/"+env.SenderTaskID)
		}
	}
	return strings.Join(parts, ", ")
}

func formatExplicitClaimCheckHint(raw json.RawMessage) string {
	cc := parseBusClaimCheckMap(raw)
	if cc == nil {
		return ""
	}
	var parts []string
	for _, k := range []string{"delivery_id", "blob_sha256", "artifact_path", "ref", "uri"} {
		if v, ok := cc[k].(string); ok && strings.TrimSpace(v) != "" {
			parts = append(parts, k+"="+strings.TrimSpace(v))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "Claim Check: " + strings.Join(parts, ", ")
}

func formatWorkspacePresenceLine(p protocol.WorkspacePresence) string {
	if p.Status == "" || p.Status == protocol.WorkspacePresenceOnline {
		return ""
	}
	if note := strings.TrimSpace(p.Note); note != "" {
		return fmt.Sprintf("[Owner Presence: %s — %s]", p.Status, note)
	}
	return fmt.Sprintf("[Owner Presence: %s]", p.Status)
}
