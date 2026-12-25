package store

// SchemaDDL defines the eight core tables and indexes specified in
// docs/active/architecture/session-bus-daemon.md.
const SchemaDDL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version    INTEGER PRIMARY KEY,
	applied_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS mailboxes (
	mailbox_id         TEXT PRIMARY KEY,
	title              TEXT NOT NULL DEFAULT '',
	host_kind          TEXT NOT NULL DEFAULT 'standalone' CHECK (host_kind IN ('orbit', 'hebi8', 'standalone')),
	host_id            TEXT NOT NULL DEFAULT 'local',
	machine_id         TEXT NOT NULL DEFAULT '',
	presence           TEXT NOT NULL DEFAULT 'idle' CHECK (presence IN ('idle', 'running', 'detached')),
	lifecycle          TEXT NOT NULL DEFAULT 'active' CHECK (lifecycle IN ('active', 'archived', 'cancelled')),
	wake_policy        TEXT NOT NULL DEFAULT 'auto' CHECK (wake_policy IN ('auto', 'urgent_only', 'passive')),
	debounce_ms        INTEGER NOT NULL DEFAULT 1200,
	remind_cooldown_ms INTEGER NOT NULL DEFAULT 15000,
	last_reminded_at   INTEGER NOT NULL DEFAULT 0,
	created_at         INTEGER NOT NULL,
	updated_at         INTEGER NOT NULL,
	closed_at          INTEGER
);

CREATE TABLE IF NOT EXISTS direct_messages (
	msg_seq         INTEGER PRIMARY KEY AUTOINCREMENT,
	msg_id          TEXT NOT NULL UNIQUE,
	to_mailbox_id   TEXT NOT NULL REFERENCES mailboxes(mailbox_id),
	from_mailbox_id TEXT NOT NULL,
	reply_to_msg_id TEXT NOT NULL DEFAULT '',
	priority        TEXT NOT NULL DEFAULT 'normal' CHECK (priority IN ('normal', 'urgent')),
	body            TEXT NOT NULL,
	meta_json       TEXT NOT NULL DEFAULT '{}',
	idempotency_key TEXT,
	state           TEXT NOT NULL DEFAULT 'unread' CHECK (state IN ('unread', 'read', 'expired')),
	notified_count  INTEGER NOT NULL DEFAULT 0,
	last_notified_at INTEGER NOT NULL DEFAULT 0,
	created_at      INTEGER NOT NULL,
	read_at         INTEGER
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_direct_messages_idempotency
	ON direct_messages(to_mailbox_id, idempotency_key)
	WHERE idempotency_key IS NOT NULL AND idempotency_key != '';

CREATE INDEX IF NOT EXISTS idx_direct_messages_to_state
	ON direct_messages(to_mailbox_id, state, msg_seq ASC);

CREATE TABLE IF NOT EXISTS topics (
	topic_id    TEXT PRIMARY KEY,
	kind        TEXT NOT NULL DEFAULT 'custom' CHECK (kind IN ('rss', 'board', 'webhook', 'timer', 'custom')),
	title       TEXT NOT NULL DEFAULT '',
	description TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL,
	updated_at  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS feed_items (
	item_seq     INTEGER PRIMARY KEY AUTOINCREMENT,
	item_id      TEXT NOT NULL UNIQUE,
	topic_id     TEXT NOT NULL REFERENCES topics(topic_id),
	dedup_key    TEXT NOT NULL,
	title        TEXT NOT NULL DEFAULT '',
	summary      TEXT NOT NULL DEFAULT '',
	url          TEXT NOT NULL DEFAULT '',
	severity     TEXT NOT NULL DEFAULT 'info' CHECK (severity IN ('info', 'important', 'urgent')),
	payload_json TEXT NOT NULL DEFAULT '{}',
	published_at INTEGER NOT NULL DEFAULT 0,
	created_at   INTEGER NOT NULL,
	UNIQUE(topic_id, dedup_key)
);

CREATE INDEX IF NOT EXISTS idx_feed_items_topic_seq
	ON feed_items(topic_id, item_seq ASC);

CREATE TABLE IF NOT EXISTS subscriptions (
	mailbox_id  TEXT NOT NULL REFERENCES mailboxes(mailbox_id),
	topic_id    TEXT NOT NULL REFERENCES topics(topic_id),
	cursor_seq  INTEGER NOT NULL DEFAULT 0,
	wake_mode   TEXT NOT NULL DEFAULT 'never' CHECK (wake_mode IN ('never', 'match', 'always')),
	wake_filter TEXT NOT NULL DEFAULT '',
	active      INTEGER NOT NULL DEFAULT 1 CHECK (active IN (0, 1)),
	created_at  INTEGER NOT NULL,
	updated_at  INTEGER NOT NULL,
	PRIMARY KEY (mailbox_id, topic_id)
);

CREATE INDEX IF NOT EXISTS idx_subscriptions_topic_active
	ON subscriptions(topic_id, active);

CREATE INDEX IF NOT EXISTS idx_subscriptions_mailbox_active
	ON subscriptions(mailbox_id, active);

CREATE TABLE IF NOT EXISTS subscription_consumed_items (
	mailbox_id TEXT NOT NULL,
	topic_id   TEXT NOT NULL,
	item_seq   INTEGER NOT NULL,
	PRIMARY KEY (mailbox_id, topic_id, item_seq)
);

CREATE TABLE IF NOT EXISTS schedules (
	schedule_id      TEXT PRIMARY KEY,
	owner_mailbox_id TEXT,
	target_kind      TEXT NOT NULL CHECK (target_kind IN ('direct', 'topic')),
	target_id        TEXT NOT NULL,
	rule_kind        TEXT NOT NULL CHECK (rule_kind IN ('once', 'interval', 'cron')),
	run_at_ms        INTEGER,
	interval_sec     INTEGER,
	cron_expr        TEXT NOT NULL DEFAULT '',
	timezone         TEXT NOT NULL DEFAULT 'UTC',
	priority         TEXT NOT NULL DEFAULT 'normal' CHECK (priority IN ('normal', 'urgent')),
	title            TEXT NOT NULL DEFAULT '',
	body             TEXT NOT NULL DEFAULT '',
	meta_json        TEXT NOT NULL DEFAULT '{}',
	max_runs         INTEGER NOT NULL DEFAULT 0,
	run_count        INTEGER NOT NULL DEFAULT 0,
	last_run_at      INTEGER,
	next_run_at      INTEGER,
	state            TEXT NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'completed', 'cancelled')),
	created_at       INTEGER NOT NULL,
	updated_at       INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_schedules_state_next
	ON schedules(state, next_run_at ASC)
	WHERE state = 'active' AND next_run_at IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_schedules_owner
	ON schedules(owner_mailbox_id, state);

CREATE INDEX IF NOT EXISTS idx_schedules_target
	ON schedules(target_kind, target_id, state);

CREATE TABLE IF NOT EXISTS rss_sources (
	source_id            TEXT PRIMARY KEY,
	topic_id             TEXT NOT NULL UNIQUE REFERENCES topics(topic_id),
	feed_url             TEXT NOT NULL UNIQUE,
	title                TEXT NOT NULL DEFAULT '',
	poll_interval_sec    INTEGER NOT NULL DEFAULT 900 CHECK (poll_interval_sec >= 60),
	etag                 TEXT NOT NULL DEFAULT '',
	last_modified        TEXT NOT NULL DEFAULT '',
	last_polled_at       INTEGER NOT NULL DEFAULT 0,
	next_poll_at         INTEGER NOT NULL DEFAULT 0,
	consecutive_failures INTEGER NOT NULL DEFAULT 0,
	last_error           TEXT NOT NULL DEFAULT '',
	enabled              INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
	created_at           INTEGER NOT NULL,
	updated_at           INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_rss_sources_enabled_next
	ON rss_sources(enabled, next_poll_at ASC)
	WHERE enabled = 1;

CREATE TABLE IF NOT EXISTS wake_tickets (
	ticket_seq      INTEGER PRIMARY KEY AUTOINCREMENT,
	ticket_id       TEXT NOT NULL UNIQUE,
	host_id         TEXT NOT NULL,
	mailbox_id      TEXT NOT NULL REFERENCES mailboxes(mailbox_id),
	reason          TEXT NOT NULL CHECK (reason IN ('direct_message', 'turn_end_unread', 'timer', 'feed_alert')),
	priority        TEXT NOT NULL DEFAULT 'normal' CHECK (priority IN ('normal', 'urgent')),
	summary         TEXT NOT NULL DEFAULT '',
	msg_ids_json    TEXT NOT NULL DEFAULT '[]',
	feed_seqs_json  TEXT NOT NULL DEFAULT '[]',
	state           TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'leased', 'acked', 'skipped', 'failed')),
	lease_owner     TEXT NOT NULL DEFAULT '',
	lease_until_ms  INTEGER NOT NULL DEFAULT 0,
	lease_seq       INTEGER NOT NULL DEFAULT 0,
	attempts        INTEGER NOT NULL DEFAULT 0,
	available_at_ms INTEGER NOT NULL,
	last_error      TEXT NOT NULL DEFAULT '',
	created_at      INTEGER NOT NULL,
	updated_at      INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_wake_tickets_host_state_avail
	ON wake_tickets(host_id, state, available_at_ms ASC, ticket_seq ASC);

CREATE INDEX IF NOT EXISTS idx_wake_tickets_mailbox_state
	ON wake_tickets(mailbox_id, state, ticket_seq ASC);
`
