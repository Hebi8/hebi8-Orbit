import type {
  BootstrapResponse, BusAlertView, BusBackplaneResponse, BusMailboxView, BusMessagePeekView, BusScheduleView, InboxItemView, TaskSummary, WorkspacePresence,
} from '../generated/protocol';
import { type api, ApiError, assertWorkWrite } from '../lib/api';
import type { GitHubPollResult, GitHubSource, RSSPollResult, RSSSource, Schedule, Subscription, WakeGate, WebhookSource } from '../lib/bus';
import { useWorkbenchStore } from '../store/useWorkbenchStore';
import { busFixtures, nextPreviewCron, type BusPreset } from './busFixtures';

type BusAPI = Pick<typeof api, Extract<keyof typeof api, `${string}Bus${string}`>>;

export function previewBus(boot: BootstrapResponse, now: number) {
  return (paTaskId: string, allTasks: () => TaskSummary[], mirror: () => { cursor_seq: number; unread: number }) => {
    const start = Date.now();
    const clock = () => now + (Date.now() - start);
    const main = 'task:' + paTaskId;
    const { webhooks, feeds, githubSources, subscriptions, schedules, gates, tickets, messages, items } = busFixtures(now, main);
    const reviewGates: BusBackplaneResponse['reviewGates'] = [
      { parentTaskId: 'lunar', workerTaskId: 'cache', reviewerTaskId: 'reviewer', adapter: 'codex',
        currentRound: 1, maxRounds: 2, state: 'in_review', lastVerdictSummary: '等待复核离线回读', updatedAt: now },
      { parentTaskId: 'lunar', workerTaskId: 'spacing', reviewerTaskId: 'reviewer', adapter: 'agy',
        currentRound: 2, maxRounds: 3, state: 'revising', lastVerdictSummary: '修订窄屏间距', updatedAt: now - 50_000 },
      { parentTaskId: 'lunar', workerTaskId: 'serial', adapter: 'claude',
        currentRound: 2, maxRounds: 2, state: 'escalated', lastVerdictSummary: '需要人工确认', updatedAt: now - 100_000 },
    ];
    const wakeupEdges: BusBackplaneResponse['wakeupEdges'] = [
      { edgeId: 'delegate', fromTaskId: 'lunar', toTaskId: 'cache', kind: 'delegation', policy: 'bidirectional', forwardDelivery: false },
      { edgeId: 'next', fromTaskId: 'cache', toTaskId: 'serial', kind: 'pipeline', policy: 'on_succeeded_once', forwardDelivery: true },
      { edgeId: 'reply', fromTaskId: 'spacing', toTaskId: 'lunar', kind: 'root_return', policy: 'on_terminal_once', forwardDelivery: true },
    ];
    const direct: Record<string, BusMessagePeekView[]> = {
      'task:lunar': messages,
      'task:cache': [{ msgId: 'cache-1', msgSeq: 91, fromMailboxId: 'task:spacing', state: 'unread', noWake: false,
        body: '请核对分屏中的图片。', createdAt: now - 20_000 }],
      'task:spacing': [{ msgId: 'spacing-1', msgSeq: 92, fromMailboxId: 'task:cache', state: 'unread', noWake: true,
        body: '布局核对已达自动跳数上限，保留这条消息。', createdAt: now - 15_000 }],
    };
    const inboxSub = subscriptions.find((sub) => sub.topic_id === 'hebi8:inbox')!;
    let presence: WorkspacePresence = { status: 'sleeping', note: '明早继续', updatedAt: now - 60_000 };
    let preset: BusPreset = 'failed';
    let next = 0;
    const polls = new Map<string, number>();
    const sampled = new Set<string>();
    const resolvedAlerts = new Set<string>();
    const enabled = () => preset !== 'disabled';
    const healthy = () => enabled() && preset !== 'unhealthy';
    function currentAlerts(): BusAlertView[] {
      const dead = preset === 'failed';
      const hop = dead || preset === 'hop';
      return [
        { seq: 86, taskId: 'spacing', alertKey: 'hop-spacing', reason: 'hop_ttl_circuit_breaker',
          title: '分屏自动回传已熔断', summary: '自动跳数达到上限，消息保留未读。', open: hop && !resolvedAlerts.has('hop-spacing'), autoHopCount: 5,
          msgIds: ['spacing-1'], ticketId: 'wake-spacing', traceId: 'trace-spacing', createdAt: now - 12_000 },
        { seq: 84, taskId: 'lunar', alertKey: 'hop-lunar', reason: 'hop_ttl_circuit_breaker',
          title: '自动回传已熔断', summary: '自动跳数达到上限，消息保留未读。', open: hop && !resolvedAlerts.has('hop-lunar'), autoHopCount: 5,
          msgIds: ['msg-in-1'], ticketId: 'wake-hop', traceId: 'trace-lunar', createdAt: now - 15_000 },
        { seq: 81, taskId: 'cache', alertKey: 'dead-cache', reason: 'wake_ticket_dead_letter', title: '唤醒票据已隔离',
          summary: '执行机器不可用', open: dead && !resolvedAlerts.has('dead-cache'), msgIds: [], ticketId: 'wake-dead', createdAt: now - 65_000 },
      ];
    }
    function setBusPreset(value: BusPreset) {
      preset = value;
      resolvedAlerts.clear();
      const weather = feeds.find((s) => s.source_id === 'weather');
      if (weather) {
        weather.consecutive_failures = value === 'failed' || value === 'rss' ? 3 : 0;
        weather.last_error = weather.consecutive_failures ? 'HTTP 503 · 暂时无法读取观测数据' : undefined;
      }
    }

    // Coasting starts with one immutable cached sample for each view, then rejects reconciliation.
    function read<T>(key: string, value: T, daemon = false): T {
      if ((daemon && !healthy()) || (sampled.has(key) && useWorkbenchStore.getState().previewPhase === 'coasting')) {
        throw new ApiError(503, 'ERR_BUS_UNAVAILABLE', enabled() ? '暂不可达' : '未启用');
      }
      sampled.add(key);
      return structuredClone(value);
    }
    function write() {
      assertWorkWrite();
      if (!healthy() || preset === 'fenced') throw new ApiError(503, 'ERR_BUS_UNAVAILABLE', '总线暂不可写');
    }
    function remove<T extends { source_id: string }>(list: T[], id: string) {
      write();
      const index = list.findIndex((s) => s.source_id === id);
      if (index < 0) throw new ApiError(404, 'ERR_NOT_FOUND', '来源已移除');
      list.splice(index, 1);
      return { source_id: id, deleted: true };
    }
    function release() {
      const triggered = gates.filter((g) => g.state === 'armed' && !g.not_during_presence?.includes(presence.status)
        && g.required_facts.every((fact) => Object.hasOwn(g.satisfied_facts, fact)));
      for (const g of triggered) {
        g.state = 'triggered';
        g.triggered_at = g.updated_at = clock();
        g.bus_delivered = true;
        tickets.unshift({ ticketId: 'wake-' + g.gate_id, state: 'pending', attempts: 0, reason: 'direct_message',
          mailboxId: g.target_mailbox, priority: g.meta?.priority ?? 'normal', availableAtMs: clock(), updatedAt: clock() });
      }
      return triggered;
    }

    function backplane(includeSettled = false, feedLimit = 30, ticketLimit = 50): BusBackplaneResponse {
      const sampledAt = clock();
      const tasks = allTasks();
      const title = (id: string) => tasks.find((t) => t.taskId === id)?.title;
      const dead = preset === 'failed';
      const live = healthy();
      const subsLive = live && preset !== 'partial';
      const recentAlerts = currentAlerts();
      const openHopAlerts = recentAlerts.filter((a) => a.open && a.reason === 'hop_ttl_circuit_breaker').length;
      Object.assign(inboxSub, mirror());
      const activeSubs = subscriptions.filter((s) => s.active);
      const ids = new Set(['task:lunar', 'task:spacing', 'task:cache', 'task:reviewer', 'task:serial', main, 'spawn:orbit',
        ...tasks.filter((t) => t.parentTaskId && !t.archivedAt).map((t) => 'task:' + t.taskId),
        ...activeSubs.map((s) => s.mailbox_id)]);
      const mailboxes = [...ids].sort().map((mailboxId): BusMailboxView => {
        const list = activeSubs.filter((s) => s.mailbox_id === mailboxId);
        const id = mailboxId.split(':')[1];
        return { mailboxId, title: title(id) ?? boot.projects.find((p) => p.projectId === id)?.displayName ?? mailboxId,
          presence: id === 'spacing' ? 'running' : id === 'cache' ? 'detached' : 'idle', machineId: 'mac-node',
          wakePolicy: id === 'spacing' ? 'urgent_only' : mailboxId === main ? 'passive' : 'auto',
          unreadDirect: direct[mailboxId]?.length ?? 0,
          activeSubscriptions: subsLive ? list.length : undefined,
          cursorLag: subsLive ? list.reduce((n, item) => n + (item.unread ?? 0), 0) : undefined };
      });
      const group = (...states: string[]) => tickets.filter((t) => states.includes(t.state));
      const pending = group('pending'), leased = group('leased'), failed = dead ? group('failed') : [];
      const settled = includeSettled ? group('acked', 'skipped') : [];
      const githubFailing = githubSources.filter((g) => g.enabled && g.consecutive_failures >= 3).length;
      const activeSchedules: BusScheduleView[] = live ? schedules.filter((sc) => sc.state === 'active').map((sc) => {
        const refMb = sc.target_kind === 'direct' ? sc.target_id : (sc.owner_mailbox_id ?? '');
        const refId = refMb.includes(':') ? refMb.slice(refMb.indexOf(':') + 1) : '';
        const task = refMb.startsWith('task:') ? tasks.find((t) => t.taskId === refId) : undefined;
        const projectId = task?.projectId ?? (refMb.startsWith('spawn:') ? refId : undefined);
        const projectTitle = projectId ? boot.projects.find((p) => p.projectId === projectId)?.displayName : undefined;
        return {
          scheduleId: sc.schedule_id,
          ownerMailboxId: sc.owner_mailbox_id,
          targetKind: sc.target_kind,
          targetId: sc.target_id,
          ruleKind: sc.rule_kind,
          intervalSec: sc.interval_sec,
          cronExpr: sc.cron_expr,
          timezone: sc.timezone,
          priority: sc.priority,
          title: sc.title,
          body: sc.body,
          state: sc.state,
          nextRunAt: sc.next_run_at,
          lastRunAt: sc.last_run_at,
          runCount: sc.run_count,
          maxRuns: sc.max_runs,
          taskTitle: task?.title,
          projectId,
          projectTitle,
        };
      }) : [];
      return {
        sampledAt, presence,
        busStatus: { enabled: enabled(), healthy: live, managed: preset !== 'hop', mode: preset === 'hop' ? 'url' : 'socket',
          pid: live ? 4231 : undefined, instanceId: live ? 'bus-preview-01' : undefined,
          fenced: live ? preset === 'fenced' : undefined, error: preset === 'unhealthy' ? '健康检查超时' : undefined },
        counts: { armed: gates.filter((g) => g.state === 'armed').length, openHopAlerts,
          ...(githubFailing > 0 && { githubFailing }),
          ...(live && { pending: pending.length, leased: leased.length, failed: failed.length,
            rssFailing: feeds.filter((f) => f.enabled && f.consecutive_failures >= 3).length }) },
        wakeTickets: live ? [pending, leased, failed, settled].flatMap((list) => list.slice(0, ticketLimit).map((ticket) => {
          const id = ticket.mailboxId.split(':')[1];
          const task = tasks.find((t) => t.taskId === id);
          const projectId = task?.projectId ?? id;
          return { ...ticket, taskTitle: task?.title, projectId, projectTitle: boot.projects.find((p) => p.projectId === projectId)?.displayName };
        })) : [],
        mailboxes: live ? mailboxes : [],
        subscriptions: subsLive ? activeSubs.map((s) => ({ mailboxId: s.mailbox_id, topicId: s.topic_id,
          cursorSeq: s.cursor_seq, cursorLag: s.unread ?? 0, wakeMode: s.wake_mode, wakeFilter: s.wake_filter })) : [],
        schedules: activeSchedules,
        recentFeedItems: live ? items.slice(0, feedLimit) : [],
        wakeGates: gates.filter((g) => g.state !== 'cancelled').map((g) => ({
          gateId: g.gate_id, title: g.title, targetMailbox: g.target_mailbox, requiredFacts: g.required_facts,
          satisfiedFacts: g.satisfied_facts, notDuringPresence: g.not_during_presence ?? [], state: g.state,
          busDelivered: g.bus_delivered, triggeredAt: g.triggered_at,
        })),
        reviewGates,
        barriers: [
          { parentTaskId: 'lunar', barrierGroup: 'layout', totalCount: 3, inFlightCount: 2,
            inFlightTaskIds: ['spacing', 'reviewer'], shortCircuit: false, ready: false },
          { parentTaskId: 'lunar', barrierGroup: 'publish', totalCount: 2, inFlightCount: 1,
            inFlightTaskIds: ['serial'], shortCircuit: true, ready: true },
        ],
        wakeupEdges,
        recentAlerts,
        runnerSpools: boot.machines.filter((m) => m.transportMode !== 'ssh_outbound').map((m) =>
          m.spool ?? { machineId: m.machineId, connected: m.status === 'online', uncertainApprovalCount: 0 }),
        unavailable: !live ? ['wakeTickets', 'mailboxes', 'subscriptions', 'schedules', 'recentFeedItems', 'rss'] : subsLive ? [] : ['subscriptions'],
      };
    }

    const methods: BusAPI = {
      async getBusBackplane({ includeSettled, feedLimit, ticketLimit } = {}) {
        return read('backplane-' + !!includeSettled, backplane(includeSettled, feedLimit, ticketLimit));
      },
      async getBusPresence() { return read('presence', presence); },
      async updateBusPresence(input) {
        write();
        presence = { ...input, updatedAt: clock() };
        release();
        return structuredClone(presence);
      },
      async listBusWebhooks() { return read('webhooks', { webhooks }); },
      async upsertBusWebhook({ source_id, secret_hmac, mode, topic_id, target_mailbox, meta, fact_template, enabled }) {
        write();
        const old = webhooks.find((w) => w.source_id === source_id);
        if (!secret_hmac?.trim() && !old?.has_secret) throw new ApiError(400, 'ERR_INVALID_INPUT', '请输入密钥');
        const source: WebhookSource = { source_id, mode, has_secret: true, fact_template, enabled,
          created_at: old?.created_at ?? clock(), updated_at: clock(),
          ...(mode === 'inbox' ? { topic_id: topic_id || 'webhook:' + source_id } : {
            target_mailbox, meta: meta ?? (target_mailbox === old?.target_mailbox ? old?.meta : undefined),
          }) };
        if (old) webhooks[webhooks.indexOf(old)] = source;
        else webhooks.unshift(source);
        return structuredClone(source);
      },
      async deleteBusWebhook(id) { return remove(webhooks, id); },
      async listBusRSS() { return read('rss', { sources: feeds }, true); },
      async upsertBusRSS({ source_id, feed_url, title, enabled, poll_interval_sec }) {
        write();
        const old = feeds.find((f) => f.source_id === source_id || f.feed_url === feed_url);
        const id = old?.source_id ?? 'feed-' + ++next;
        const source: RSSSource = { last_polled_at: 0, consecutive_failures: 0, created_at: clock(), ...old,
          source_id: id, topic_id: 'rss:' + id, feed_url, title, enabled, poll_interval_sec, updated_at: clock(),
          next_poll_at: enabled ? clock() + poll_interval_sec * 1000 : 0 };
        if (old) feeds[feeds.indexOf(old)] = source;
        else feeds.unshift(source);
        return structuredClone({ source });
      },
      async deleteBusRSS(id) { return remove(feeds, id); },
      async listBusGitHub() { return read('github', { sources: githubSources }); },
      async upsertBusGitHub(input) {
        write();
        const repo = input.repo.trim();
        const old = githubSources.find((g) => g.source_id === input.source_id || (!input.source_id && g.repo === repo));
        const id = old?.source_id ?? (input.source_id?.trim() || repo.toLowerCase().replace('/', '-'));
        const mode = input.mode || 'inbox';
        const source: GitHubSource = {
          last_polled_at: 0, consecutive_failures: 0, created_at: clock(), ...old,
          source_id: id, repo, events: input.events.length ? input.events : ['workflow_runs', 'releases'],
          branch_filter: input.branch_filter ?? '', workflow_filter: input.workflow_filter ?? '',
          mode, fact_template: input.fact_template ?? '', poll_interval_sec: Math.max(15, input.poll_interval_sec || 30),
          enabled: input.enabled, updated_at: clock(),
          next_poll_at: input.enabled ? clock() + Math.max(15, input.poll_interval_sec || 30) * 1000 : 0,
          ...(mode === 'inbox'
            ? { topic_id: input.topic_id || 'github:' + repo, target_mailbox: undefined, meta: undefined }
            : { target_mailbox: input.target_mailbox, topic_id: undefined, meta: input.meta }),
        };
        if (old) githubSources[githubSources.indexOf(old)] = source;
        else githubSources.unshift(source);
        return structuredClone({ source });
      },
      async deleteBusGitHub(id) { return remove(githubSources, id); },
      async pollBusGitHubNow(id) {
        write();
        const source = githubSources.find((g) => g.source_id === id);
        if (!source) throw new ApiError(404, 'ERR_NOT_FOUND', '来源不存在');
        const pass = polls.get('gh:' + id) ?? 0;
        polls.set('gh:' + id, pass + 1);
        source.last_polled_at = source.updated_at = clock();
        source.next_poll_at = source.enabled ? clock() + source.poll_interval_sec * 1000 : 0;
        const result: GitHubPollResult = { source_id: id, repo: source.repo, emitted_events: 0, status_code: 200 };
        if (pass % 2 === 0) {
          result.status_code = 304;
          result.not_modified = true;
        } else {
          result.emitted_events = 1;
          const itemSeq = items[0].itemSeq + 1;
          items.unshift({
            itemSeq,
            topicId: source.topic_id || 'github:' + source.repo,
            severity: 'info',
            title: `[${source.repo}] CI · success`,
            publishedAt: clock(),
            dedupKey: `gh:${id}:${itemSeq}`,
          });
        }
        return structuredClone({ results: [result], source });
      },
      async pollBusRSSNow(id) {
        write();
        const source = feeds.find((f) => f.source_id === id);
        if (!source) throw new ApiError(404, 'ERR_NOT_FOUND', '来源不存在');
        const pass = polls.get(id) ?? 0;
        polls.set(id, pass + 1);
        source.last_polled_at = source.updated_at = clock();
        source.next_poll_at = source.enabled ? clock() + source.poll_interval_sec * 1000 : 0;
        const result: RSSPollResult = { source_id: id, topic_id: source.topic_id,
          status_code: 200, fetched_items: 0, inserted_items: 0, wake_tickets: 0 };
        if (id === 'weather') {
          source.consecutive_failures++;
          source.last_error = result.error = 'HTTP 503 · 暂时无法读取观测数据';
          result.status_code = 503;
        } else if (pass % 3 === 1) {
          result.status_code = 304;
          result.not_modified = true;
        } else {
          result.fetched_items = 1;
          if (pass % 3 === 0) {
            result.inserted_items = 1;
            const itemSeq = items[0].itemSeq + 1;
            const title = 'Release · ' + (source.title || id);
            items.unshift({ itemSeq, topicId: source.topic_id, severity: 'important', title, publishedAt: clock(), dedupKey: id + '-' + itemSeq });
            for (const sub of subscriptions.filter((s) => s.active && s.topic_id === source.topic_id)) {
              sub.unread = (sub.unread ?? 0) + 1;
              const hit = sub.wake_filter.toLowerCase().split(',').some((clause) =>
                clause.trim().replace(/^severity:/, '').split('|').some((v) => v && (v === 'important' || title.toLowerCase().includes(v))));
              if (sub.wake_mode === 'always' || (sub.wake_mode === 'match' && hit)) {
                result.wake_tickets++;
                tickets.unshift({ ticketId: 'rss-wake-' + ++next, mailboxId: sub.mailbox_id, reason: 'feed_alert',
                  priority: 'normal', state: 'pending', attempts: 0, availableAtMs: clock(), updatedAt: clock() });
              }
            }
          }
        }
        return { results: [result] };
      },
      async listBusSubscriptions({ mailboxId, topicId, includeInactive } = {}) {
        Object.assign(inboxSub, mirror());
        return read('subscriptions', { subscriptions: subscriptions.filter((s) => (includeInactive || s.active)
          && (!mailboxId || s.mailbox_id === mailboxId) && (!topicId || s.topic_id === topicId)) }, true);
      },
      async subscribeBusTopic(input) {
        write();
        const old = subscriptions.find((s) => s.mailbox_id === input.mailbox_id && s.topic_id === input.topic_id);
        const subscription: Subscription = { cursor_seq: 0, created_at: clock(), ...old, ...input, active: true, updated_at: clock() };
        if (old) Object.assign(old, subscription);
        else subscriptions.push(subscription);
        return structuredClone({ subscription });
      },
      async unsubscribeBusTopic({ mailbox_id, topic_id }) {
        write();
        const sub = subscriptions.find((s) => s.mailbox_id === mailbox_id && s.topic_id === topic_id);
        if (sub) sub.active = false;
        return { ok: true };
      },
      async listBusSchedules({ state = 'active', ownerMailboxId, targetId } = {}) {
        return read('schedule-' + state, { schedules: schedules.filter((s) => (state === 'all' || s.state === state)
          && (!ownerMailboxId || s.owner_mailbox_id === ownerMailboxId) && (!targetId || s.target_id === targetId)) }, true);
      },
      async createBusSchedule(input) {
        write();
        const created_at = clock();
        const schedule: Schedule = { ...input, schedule_id: 'sc-' + ++next, state: 'active', run_count: 0,
          timezone: input.rule_kind === 'cron' ? input.timezone : 'UTC', created_at, updated_at: created_at };
        if (input.rule_kind === 'once') {
          schedule.run_at_ms = 'delay_sec' in input ? created_at + input.delay_sec * 1000 : Date.parse(input.run_at);
          schedule.next_run_at = schedule.run_at_ms;
          schedule.max_runs = 1;
        } else if (input.rule_kind === 'interval') {
          schedule.next_run_at = created_at + input.interval_sec * 1000;
        } else {
          schedule.next_run_at = nextPreviewCron(input.cron_expr, input.timezone, created_at);
        }
        schedules.unshift(schedule);
        return structuredClone({ schedule });
      },
      async cancelBusSchedule(id) {
        write();
        const schedule = schedules.find((s) => s.schedule_id === id)!;
        if (schedule.state === 'active') {
          schedule.state = 'cancelled';
          schedule.next_run_at = undefined;
          schedule.updated_at = clock();
        }
        return structuredClone({ schedule });
      },
      async listBusGates({ state = 'all' } = {}) {
        return read('gates-' + state, { gates: gates.filter((g) => state === 'all' || g.state === state) });
      },
      async createBusGate(input) {
        write();
        const gate: WakeGate = { ...input, gate_id: 'gate-' + ++next, state: 'armed', bus_delivered: false,
          title: input.title || Array.from(input.wake_prompt).slice(0, 64).join(''), satisfied_facts: {},
          created_at: clock(), updated_at: clock() };
        gates.unshift(gate);
        return structuredClone(gate);
      },
      async deleteBusGate(id) {
        write();
        const gate = gates.find((g) => g.gate_id === id)!;
        if (gate.state === 'armed') {
          gate.state = 'cancelled';
          gate.updated_at = clock();
        }
        return structuredClone(gate);
      },
      async signalBusGate({ fact, evidence = '' }) {
        write();
        fact = fact.trim();
        if (!fact || Array.from(evidence).length > 500) throw new ApiError(400, 'ERR_INVALID_INPUT', '请检查事实和证据');
        const matches = gates.filter((g) => g.state === 'armed' && g.required_facts.includes(fact));
        for (const g of matches) {
          g.satisfied_facts = { ...g.satisfied_facts, [fact]: evidence.trim() || 'ok' };
          g.updated_at = clock();
        }
        return structuredClone({ fact, updated: matches.length, triggered: release() });
      },
      async peekBusMessages({ mailboxId, afterSeq = 0, limit = 20, msgId }) {
        if (!healthy()) throw new ApiError(503, 'ERR_BUS_UNAVAILABLE', '暂不可达');
        const unread = direct[mailboxId] ?? [];
        const page = msgId ? unread.filter((m) => m.msgId === msgId) : unread.filter((m) => m.msgSeq > afterSeq).slice(0, limit);
        return structuredClone({ messages: page, remainingUnread: unread.length });
      },
      async resolveBusAlert(req) {
        assertWorkWrite();
        const alertKey = req.alertKey?.trim() ?? '';
        const taskId = req.taskId?.trim() ?? '';
        if (!alertKey && !taskId) throw new ApiError(400, 'ERR_INVALID_INPUT', 'alertKey or taskId is required');
        let resolvedCount = 0;
        for (const a of currentAlerts()) {
          if (!a.open) continue;
          if (alertKey && a.alertKey !== alertKey) continue;
          if (taskId && a.taskId !== taskId) continue;
          resolvedAlerts.add(a.alertKey);
          resolvedCount++;
        }
        return { resolvedCount };
      },
    };
    const openAlerts = () => currentAlerts().filter((a) => a.open);
    const openAlertInboxItems = (): InboxItemView[] => {
      const tasksById = new Map(allTasks().map((t) => [t.taskId, t]));
      return openAlerts().map((a) => ({
        inboxId: a.alertKey,
        projectId: tasksById.get(a.taskId)?.projectId ?? 'orbit',
        taskId: a.taskId,
        category: 'task_blocked',
        refId: a.alertKey,
        title: a.title,
        summary: a.summary,
        priority: 1,
        state: 'open',
        createdAt: a.createdAt,
        updatedAt: a.createdAt,
      }));
    };
    return { methods: { ...methods, setBusPreset }, reviewGates, wakeupEdges, openAlerts, openAlertInboxItems };
  };
}
