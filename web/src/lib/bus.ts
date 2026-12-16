import type { BusBackplaneCounts, BusSpawnOptions, WebhookMeta, WorkspacePresenceStatus } from '../generated/protocol';

// Existing Hub Store and busd management endpoints expose their original snake_case JSON.
// The camelCase backplane, peek, presence and nested spawn types come from the protocol.
export interface WebhookInput {
  source_id: string;
  secret_hmac?: string;
  mode: 'inbox' | 'immediate';
  target_mailbox?: string;
  topic_id?: string;
  fact_template?: string;
  enabled: boolean;
  meta?: WebhookMeta;
}

export interface WebhookSource extends Omit<WebhookInput, 'secret_hmac'> {
  has_secret: boolean;
  created_at: number;
  updated_at: number;
}

export interface RSSInput {
  source_id?: string;
  feed_url: string;
  title: string;
  poll_interval_sec: number;
  enabled: boolean;
}

export interface RSSSource extends RSSInput {
  source_id: string;
  topic_id: string;
  last_polled_at: number;
  next_poll_at: number;
  consecutive_failures: number;
  last_error?: string;
  created_at: number;
  updated_at: number;
}

export interface RSSPollResult {
  source_id: string;
  topic_id: string;
  status_code?: number;
  not_modified?: boolean;
  fetched_items: number;
  inserted_items: number;
  wake_tickets: number;
  error?: string;
}

export interface SubscriptionInput {
  mailbox_id: string;
  topic_id: string;
  topic_kind?: string;
  wake_mode: 'never' | 'always' | 'match';
  wake_filter: string;
}

export interface Subscription extends SubscriptionInput {
  topic_title?: string;
  cursor_seq: number;
  active: boolean;
  unread?: number;
  created_at: number;
  updated_at: number;
}

export type Priority = 'normal' | 'urgent';

interface ScheduleFields {
  title?: string;
  body: string;
  target_kind: 'direct' | 'topic';
  target_id: string;
  owner_mailbox_id?: string;
  priority: Priority;
  max_runs: number;
  meta?: { spawn?: BusSpawnOptions };
}

export type ScheduleInput = ScheduleFields & (
  | { rule_kind: 'once'; delay_sec: number }
  | { rule_kind: 'once'; run_at: string }
  | { rule_kind: 'interval'; interval_sec: number }
  | { rule_kind: 'cron'; cron_expr: string; timezone: string }
);

export interface Schedule extends ScheduleFields {
  schedule_id: string;
  rule_kind: ScheduleInput['rule_kind'];
  interval_sec?: number;
  run_at_ms?: number;
  cron_expr?: string;
  timezone: string;
  run_count: number;
  state: 'active' | 'completed' | 'cancelled';
  last_run_at?: number;
  next_run_at?: number;
  created_at: number;
  updated_at: number;
}

export interface GateInput {
  title?: string;
  target_mailbox: string;
  required_facts: string[];
  not_during_presence?: WorkspacePresenceStatus[];
  wake_prompt: string;
  meta?: {
    priority?: Priority;
    spawn?: BusSpawnOptions;
    suppress_single_return?: boolean;
    milestone_preset?: boolean;
  };
}

export interface WakeGate extends GateInput {
  title: string;
  gate_id: string;
  satisfied_facts: Record<string, string>;
  state: 'armed' | 'triggered' | 'cancelled';
  bus_delivered: boolean;
  created_at: number;
  updated_at: number;
  triggered_at?: number;
}

export function pipelineMark(counts?: BusBackplaneCounts) {
  if ((counts?.failed ?? 0) > 0 || (counts?.rssFailing ?? 0) > 0) return 'failed';
  return counts && counts.openHopAlerts > 0 ? 'needs-you' : null;
}

export function webhookConfig(source: WebhookSource): WebhookInput {
  const { source_id, mode, topic_id, target_mailbox, meta, fact_template, enabled } = source;
  return { source_id, mode, enabled, fact_template, ...(mode === 'inbox' ? { topic_id } : { target_mailbox, meta }) };
}

export function rssConfig({ source_id, feed_url, title, poll_interval_sec, enabled }: RSSSource): RSSInput {
  return { source_id, feed_url, title, poll_interval_sec, enabled };
}
