import type {
  BusBackplaneCounts,
  BusBackplaneResponse,
  BusScheduleView,
  BusSpawnOptions,
  BusSubscriptionView,
  BusWakeGateView,
  WebhookMeta,
  WorkspacePresenceStatus,
} from '../generated/protocol.ts';
import { hhmm } from './format.ts';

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

export type GitHubEventKind = 'workflow_runs' | 'releases' | 'pulls';

export interface GitHubSourceInput {
  source_id?: string;
  repo: string;
  events: GitHubEventKind[];
  branch_filter?: string;
  workflow_filter?: string;
  mode: 'inbox' | 'immediate';
  topic_id?: string;
  target_mailbox?: string;
  fact_template?: string;
  meta?: WebhookMeta;
  poll_interval_sec: number;
  enabled: boolean;
}

export interface GitHubSource extends GitHubSourceInput {
  source_id: string;
  consecutive_failures: number;
  last_error?: string;
  last_polled_at: number;
  next_poll_at: number;
  created_at: number;
  updated_at: number;
}

export interface GitHubPollResult {
  source_id: string;
  repo: string;
  not_modified?: boolean;
  baselined?: boolean;
  emitted_events: number;
  status_code?: number;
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
  if ((counts?.failed ?? 0) > 0 || (counts?.rssFailing ?? 0) > 0 || (counts?.githubFailing ?? 0) > 0) return 'failed';
  return counts && counts.openHopAlerts > 0 ? 'needs-you' : null;
}

export function webhookConfig(source: WebhookSource): WebhookInput {
  const { source_id, mode, topic_id, target_mailbox, meta, fact_template, enabled } = source;
  return { source_id, mode, enabled, fact_template, ...(mode === 'inbox' ? { topic_id } : { target_mailbox, meta }) };
}

export function rssConfig({ source_id, feed_url, title, poll_interval_sec, enabled }: RSSSource): RSSInput {
  return { source_id, feed_url, title, poll_interval_sec, enabled };
}

export function githubConfig(source: GitHubSource): GitHubSourceInput {
  const {
    source_id,
    repo,
    events,
    branch_filter,
    workflow_filter,
    mode,
    topic_id,
    target_mailbox,
    fact_template,
    meta,
    poll_interval_sec,
    enabled,
  } = source;
  return {
    source_id,
    repo,
    events,
    branch_filter,
    workflow_filter,
    mode,
    fact_template,
    poll_interval_sec,
    enabled,
    ...(mode === 'inbox' ? { topic_id } : { target_mailbox, meta }),
  };
}

export interface TaskWakeBindings {
  schedules: BusScheduleView[];
  subscriptions: BusSubscriptionView[];
  wakeGates: BusWakeGateView[];
}

function parseTaskIdFromMailbox(mb?: string): string {
  if (!mb || !mb.startsWith('task:')) return '';
  return mb.slice(5).trim();
}

/**
 * Indexes active schedules, waking topic subscriptions (`wakeMode !== 'never'`),
 * and armed wake gates per taskId from a BusBackplaneResponse sample.
 */
export function indexTaskWakeBindings(
  sample?: Pick<BusBackplaneResponse, 'schedules' | 'subscriptions' | 'wakeGates'> | null,
): Map<string, TaskWakeBindings> {
  const map = new Map<string, TaskWakeBindings>();
  if (!sample) return map;
  const ensure = (taskId: string): TaskWakeBindings => {
    let entry = map.get(taskId);
    if (!entry) {
      entry = { schedules: [], subscriptions: [], wakeGates: [] };
      map.set(taskId, entry);
    }
    return entry;
  };
  for (const sc of sample.schedules ?? []) {
    if (sc.state !== 'active') continue;
    const ids = new Set<string>();
    if (sc.targetKind === 'direct') {
      const tid = parseTaskIdFromMailbox(sc.targetId);
      if (tid) ids.add(tid);
    }
    const ownerTid = parseTaskIdFromMailbox(sc.ownerMailboxId);
    if (ownerTid) ids.add(ownerTid);
    for (const tid of ids) {
      ensure(tid).schedules.push(sc);
    }
  }
  for (const sub of sample.subscriptions ?? []) {
    if (sub.wakeMode === 'never') continue;
    const tid = parseTaskIdFromMailbox(sub.mailboxId);
    if (tid) ensure(tid).subscriptions.push(sub);
  }
  for (const g of sample.wakeGates ?? []) {
    if (g.state !== 'armed') continue;
    const tid = parseTaskIdFromMailbox(g.targetMailbox);
    if (tid) ensure(tid).wakeGates.push(g);
  }
  return map;
}

export function getTaskWakeBindings(
  sample: Pick<BusBackplaneResponse, 'schedules' | 'subscriptions' | 'wakeGates'> | null | undefined,
  taskId: string,
): TaskWakeBindings {
  return indexTaskWakeBindings(sample).get(taskId) ?? { schedules: [], subscriptions: [], wakeGates: [] };
}

export function formatScheduleRuleSummary(sc: Pick<BusScheduleView, 'ruleKind' | 'intervalSec' | 'cronExpr'>): string {
  if (sc.ruleKind === 'once') return '单次';
  if (sc.ruleKind === 'interval') {
    const sec = sc.intervalSec ?? 0;
    if (sec > 0 && sec % 3600 === 0) return sec === 3600 ? '每小时' : `每 ${sec / 3600} 小时`;
    if (sec > 0 && sec % 60 === 0) return `每 ${sec / 60} 分钟`;
    return sec > 0 ? `每 ${sec} 秒` : '固定间隔';
  }
  const m = /^(\d+) (\d+) \* \* (\*|1-5)$/.exec(sc.cronExpr ?? '');
  if (m) return `${m[3] === '*' ? '每天' : '工作日'} ${m[2].padStart(2, '0')}:${m[1].padStart(2, '0')}`;
  return sc.cronExpr || 'Cron';
}

export function formatTaskArmedHint(bindings?: TaskWakeBindings | null): string {
  if (!bindings) return '';
  const scCount = bindings.schedules.length;
  const extCount = bindings.subscriptions.length + bindings.wakeGates.length;
  if (scCount === 0 && extCount === 0) return '';
  let earliestNext = 0;
  for (const sc of bindings.schedules) {
    if (sc.nextRunAt && sc.nextRunAt > 0 && (earliestNext === 0 || sc.nextRunAt < earliestNext)) {
      earliestNext = sc.nextRunAt;
    }
  }
  const nextSuffix = earliestNext > 0 ? ` · 下次 ${hhmm(earliestNext)}` : '';
  if (scCount > 0 && extCount === 0) {
    return `挂有 ${scCount} 项定时${nextSuffix}`;
  }
  if (scCount > 0) {
    return `挂有 ${scCount} 项定时与 ${extCount} 项外部监听${nextSuffix}`;
  }
  return `挂有 ${extCount} 项外部监听`;
}
