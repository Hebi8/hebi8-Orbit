import type { BusFeedItemView, BusMessagePeekView, BusWakeTicketView } from '../generated/protocol';
import type { GitHubSource, RSSSource, Schedule, Subscription, WakeGate, WebhookSource } from '../lib/bus';
import { parseCron } from '../pages/pipelines/scheduleRules';

export const busPresets = [
  ['normal', '正常'], ['hop', '仅防环告警'], ['failed', '死信与 RSS 失败'], ['rss', '仅 RSS 失败'],
  ['disabled', '未启用'], ['unhealthy', '暂不可达'], ['fenced', '围栏只读'], ['partial', '订阅采样失败'],
] as const;
export type BusPreset = typeof busPresets[number][0];

// Walk real instants in the selected zone, so a local DST gap cannot invent a run.
export function nextPreviewCron(expr: string, timeZone: string, now: number) {
  const [minutes, hours, days, months, weekdays] = parseCron(expr);
  const fields = expr.trim().split(/\s+/);
  const wildcard = (value: string) => value.split(',').some((v) => v === '*' || v === '*/1');
  const bothRestricted = !wildcard(fields[2]) && !wildcard(fields[4]);
  const local = new Intl.DateTimeFormat('en-GB', {
    timeZone, year: 'numeric', month: 'numeric', day: 'numeric', hour: 'numeric', minute: 'numeric', hourCycle: 'h23',
  });
  const limit = now + 8 * 366 * 86_400_000;
  for (let t = now - now % 60_000 + 60_000; t <= limit;) {
    const { year, month, day, hour, minute } = Object.fromEntries(local.formatToParts(t).map((p) => [p.type, Number(p.value)]));
    const week = weekdays.has(new Date(Date.UTC(year, month - 1, day)).getUTCDay());
    const matchesDay = bothRestricted ? days.has(day) || week : days.has(day) && week;
    const matchesHour = months.has(month) && matchesDay && hours.has(hour);
    if (matchesHour && minutes.has(minute)) return t;
    t += (matchesHour ? 1 : 60 - minute) * 60_000;
  }
  throw new Error('此规则在未来八年内没有匹配的时刻');
}

export function busFixtures(now: number, main: string) {
  const times = { created_at: now - 86_400_000, updated_at: now - 120_000 };
  const spawn = { machineId: 'mac-node', adapter: 'codex' as const, model: 'gpt-5.5', effort: 'high',
    title: '检查构建结果', tags: ['ci', 'build'] };
  const webhooks: WebhookSource[] = [
    { ...times, source_id: 'build', mode: 'inbox', topic_id: 'webhook:build',
      fact_template: 'ci:{{source}}={{status}}', has_secret: true, enabled: true },
    { ...times, source_id: 'deploy', mode: 'immediate', target_mailbox: 'spawn:orbit',
      meta: { spawn }, has_secret: true, enabled: true },
  ];
  const feeds: RSSSource[] = [
    { ...times, source_id: 'releases', title: 'Orbit 发布记录', feed_url: 'https://example.com/releases.atom',
      topic_id: 'rss:releases', enabled: true, poll_interval_sec: 600, last_polled_at: now - 180_000,
      next_poll_at: now + 420_000, consecutive_failures: 0 },
    { ...times, source_id: 'weather', title: '潮汐观测站', feed_url: 'https://example.org/tides.xml',
      topic_id: 'rss:weather', enabled: true, poll_interval_sec: 1800, last_polled_at: now - 900_000,
      next_poll_at: now + 900_000, consecutive_failures: 3, last_error: 'HTTP 503 · 暂时无法读取观测数据' },
    { ...times, source_id: 'notes', title: '', feed_url: 'https://example.com/notes.xml',
      topic_id: 'rss:notes', enabled: false, poll_interval_sec: 900, last_polled_at: 0, next_poll_at: 0, consecutive_failures: 0 },
  ];
  const githubSources: GitHubSource[] = [
    { ...times, source_id: 'example-org-orbit-app', repo: 'example-org/orbit-app',
      events: ['workflow_runs', 'releases'], branch_filter: 'master', workflow_filter: '',
      mode: 'inbox', topic_id: 'github:example-org/orbit-app', poll_interval_sec: 30,
      enabled: true, consecutive_failures: 0, last_polled_at: now - 18_000, next_poll_at: now + 12_000 },
  ];
  const subscription = { ...times, active: true, wake_filter: '', cursor_seq: 42 };
  const subscriptions: Subscription[] = [
    { ...subscription, mailbox_id: main, topic_id: 'rss:releases', wake_mode: 'never', unread: 2 },
    { ...subscription, mailbox_id: 'task:cache', topic_id: 'rss:releases', wake_mode: 'always', unread: 1 },
    { ...subscription, mailbox_id: 'spawn:orbit', topic_id: 'rss:releases', wake_mode: 'match',
      wake_filter: 'severity:urgent|important,release|outage', cursor_seq: 68 },
    { ...subscription, mailbox_id: 'task:lunar', topic_id: 'webhook:build', wake_mode: 'never', unread: 1 },
    { ...subscription, mailbox_id: main, topic_id: 'hebi8:inbox', wake_mode: 'never' },
    { ...subscription, mailbox_id: main, topic_id: 'workspace:presence', wake_mode: 'never' },
    { ...subscription, mailbox_id: 'task:lunar', topic_id: 'daily:brief', wake_mode: 'match', wake_filter: '晨报' },
  ];
  const items: BusFeedItemView[] = [
    { itemSeq: 79, topicId: 'webhook:build', severity: 'info', title: '持续集成通过', publishedAt: now - 40_000, dedupKey: 'build:941' },
    { itemSeq: 68, topicId: 'rss:releases', severity: 'important', title: 'Release · 预览版更新', publishedAt: now - 320_000, dedupKey: 'release:68' },
    { itemSeq: 64, topicId: 'tide:station', severity: 'urgent', title: '港口潮位预警', publishedAt: now - 240_000, dedupKey: 'tide:64' },
    { itemSeq: 49, topicId: 'rss:releases', severity: 'info', title: '媒体缓存修订', publishedAt: now - 480_000, dedupKey: 'release:49' },
  ];
  const schedule = { ...times, priority: 'normal', timezone: 'UTC', target_kind: 'direct', rule_kind: 'once',
    run_count: 0, max_runs: 1, state: 'active' } as const;
  const schedules: Schedule[] = [
    { ...schedule, schedule_id: 'sc-check', target_id: 'task:cache', title: '复查离线回读', body: '检查缓存是否仍可读取。',
      owner_mailbox_id: 'task:lunar', next_run_at: now + 720_000, run_at_ms: now + 720_000 },
    { ...schedule, schedule_id: 'sc-context-watch', target_id: 'task:context', title: '晚间构建与依赖检查',
      body: '检查主干依赖和 CI 状态，无变化保持静默。', owner_mailbox_id: 'task:context',
      rule_kind: 'interval', interval_sec: 1800, max_runs: 0, next_run_at: now + 1_200_000 },
    { ...schedule, schedule_id: 'sc-hour', target_id: 'spawn:orbit', title: '构建巡检', body: '核验本轮构建。', meta: { spawn },
      rule_kind: 'interval', interval_sec: 3600, run_count: 3, max_runs: 8, last_run_at: now - 420_000, next_run_at: now + 3_180_000 },
    { ...schedule, schedule_id: 'sc-brief', target_id: 'daily:brief', target_kind: 'topic', title: '工作日晨报', body: '晨报 · 今日交付情况',
      rule_kind: 'cron', cron_expr: '0 9 * * 1-5', timezone: 'Asia/Tokyo',
      next_run_at: nextPreviewCron('0 9 * * 1-5', 'Asia/Tokyo', now), max_runs: 0 },
    { ...schedule, schedule_id: 'sc-done', target_id: main, body: '整理上个周期的工作摘要', state: 'completed',
      run_count: 1, run_at_ms: now - 120_000, last_run_at: now - 120_000 },
    { ...schedule, schedule_id: 'sc-stop', target_id: 'task:spacing', body: '更新界面检查清单', state: 'cancelled',
      rule_kind: 'interval', interval_sec: 1200, max_runs: 0, updated_at: now - 500_000 },
  ];
  const shared = 'review:cache=approved';
  const gates: WakeGate[] = [
    { ...times, gate_id: 'gate-a', title: '门 A · 缓存验收', target_mailbox: 'task:lunar', state: 'armed', bus_delivered: false,
      required_facts: ['task:cache=succeeded', shared], satisfied_facts: { 'task:cache=succeeded': '' }, wake_prompt: '确认离线缓存交付。' },
    { ...times, gate_id: 'gate-b', title: '门 B · 发布检查', target_mailbox: 'task:serial', state: 'armed', bus_delivered: false,
      required_facts: [shared], satisfied_facts: {}, not_during_presence: ['sleeping'], wake_prompt: '安排发布检查。', meta: { priority: 'urgent' } },
    { ...times, gate_id: 'gate-c', title: '同步构建记录', target_mailbox: main, state: 'triggered', bus_delivered: false,
      required_facts: ['ci:build=passed'], satisfied_facts: { 'ci:build=passed': '构建 941 已通过' },
      wake_prompt: '记录最新构建。', triggered_at: now - 40_000 },
  ];
  const tickets: BusWakeTicketView[] = [
    { ticketId: 'wake-retry', mailboxId: 'task:lunar', reason: 'direct_message', priority: 'normal', state: 'pending',
      attempts: 2, availableAtMs: now + 185_000, lastError: '会话忙，等待退避', updatedAt: now - 5000 },
    { ticketId: 'wake-timer', mailboxId: 'spawn:orbit', reason: 'timer', priority: 'urgent', state: 'pending',
      attempts: 0, availableAtMs: now - 1000, updatedAt: now - 2000 },
    { ticketId: 'wake-lease', mailboxId: 'task:cache', reason: 'turn_end_unread', priority: 'normal', state: 'leased',
      attempts: 1, availableAtMs: now - 5000, leaseUntilMs: now + 75_000, updatedAt: now - 4000 },
    { ticketId: 'wake-dead', mailboxId: 'spawn:atlas', reason: 'feed_alert', feedTitles: ['采样表已更新'], priority: 'urgent', state: 'failed',
      attempts: 5, availableAtMs: now - 70_000, lastError: '未找到可用执行机器', updatedAt: now - 65_000 },
    ...Array.from({ length: 62 }, (_, i) => ({
      ticketId: 'history-' + (62 - i), mailboxId: i % 2 ? main : 'task:spacing', reason: i % 2 ? 'feed_alert' : 'timer',
      priority: 'normal', state: i % 2 ? 'skipped' : 'acked', attempts: 1,
      ...(i === 0 && { runs: [{ taskId: 'spacing', title: '分屏输入基线', attemptId: 'spacing-a1', state: 'running' as const }] }),
      availableAtMs: now - (i + 2) * 60_000, updatedAt: now - (i + 1) * 60_000,
    })),
  ];
  const messages: BusMessagePeekView[] = Array.from({ length: 23 }, (_, i) => ({
    msgSeq: 4 * i + 1, msgId: 'msg-in-' + (i + 1), fromMailboxId: 'task:cache', noWake: i < 2,
    body: i === 0 ? '缓存核对请求已达自动跳数上限。' : i === 1 ? '静默广播 · 文件索引完成。' : `回读记录 ${i + 1} · 离线样本可用`,
    state: 'unread', createdAt: now - (23 - i) * 5000,
  }));
  return { webhooks, feeds, githubSources, subscriptions, schedules, gates, tickets, messages, items };
}
