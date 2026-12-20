// @vitest-environment happy-dom
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { api, apiFetch, webhookURL } from '../src/lib/api';
import { pipelineMark, rssConfig, webhookConfig } from '../src/lib/bus';
import { defaultCurfew } from '../src/lib/orbit';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';
import { createPreviewApi } from '../src/preview/api';
import { retainBusSections } from '../src/hooks/queries';

let http;
beforeEach(() => {
  store.setState({ curfewCutoff: defaultCurfew, curfewActive: false, previewPhase: null, wsStatus: 'live', hubLatency: 12 });
  http = vi.fn(async () => new Response('{}'));
  vi.stubGlobal('fetch', http);
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  sessionStorage.clear();
});

function request(path, method = 'GET', body) {
  const [url, options] = http.mock.calls.at(-1);
  expect(url).toBe('/api/v1/bus/' + path);
  expect(options.method).toBe(method);
  expect(options.credentials).toBe('omit');
  if (method !== 'GET') expect(options.headers.get('X-Orbit-Request')).toBe('1');
  expect(options.body && JSON.parse(options.body)).toEqual(body);
}

test('backplane, presence and peek use camelCase. ID lookup does not send pagination', async () => {
  await api.getBusBackplane();
  request('backplane?includeSettled=0&feedLimit=30&ticketLimit=50');
  await api.getBusBackplane({ includeSettled: true, feedLimit: 12, ticketLimit: 100 });
  request('backplane?includeSettled=1&feedLimit=12&ticketLimit=100');
  await api.getBusPresence();
  request('presence');
  await api.updateBusPresence({ status: 'focus', note: '' });
  request('presence', 'PUT', { status: 'focus', note: '' });
  await api.peekBusMessages({ mailboxId: 'task:lunar', afterSeq: 13 });
  request('messages/peek?mailboxId=task%3Alunar&afterSeq=13&limit=20');
  await api.peekBusMessages({ mailboxId: 'task:lunar', msgId: 'id/1', limit: 1 });
  request('messages/peek?mailboxId=task%3Alunar&msgId=id%2F1');
});

test('management calls send exact snake_case envelopes, nested spawn fields and encoded IDs', async () => {
  const meta = { spawn: { machineId: 'mac-node', adapter: 'agy', tags: ['ci'] } };
  const hook = { mode: 'immediate', source_id: 'build', target_mailbox: 'spawn:orbit', meta, enabled: false };
  await api.listBusWebhooks();
  request('webhooks');
  await api.upsertBusWebhook(hook);
  request('webhooks', 'POST', hook);
  await api.deleteBusWebhook('a/b');
  request('webhooks/a%2Fb', 'DELETE');
  const rss = { source_id: 'f', feed_url: 'https://example.com/feed.xml', title: '', enabled: false, poll_interval_sec: 655 };
  await api.listBusRSS();
  request('rss');
  await api.upsertBusRSS({ ...rss, subscribe_mailbox_id: 'task:cache', topic_id: 'rss:f' });
  request('rss', 'POST', { action: 'upsert', ...rss });
  await api.pollBusRSSNow('f');
  request('rss', 'POST', { action: 'poll_now', source_id: 'f' });
  await expect(api.pollBusRSSNow(' ')).rejects.toMatchObject({ status: 400 });
  await api.deleteBusRSS('f?a');
  request('rss/f%3Fa', 'DELETE');
  const pair = { mailbox_id: 'task:lunar', topic_id: 'rss:f' };
  const sub = { ...pair, wake_mode: 'never', wake_filter: '' };
  await api.listBusSubscriptions({ mailboxId: 'task:lunar', topicId: 'rss:f', includeInactive: true });
  request('subscriptions?mailbox_id=task%3Alunar&topic_id=rss%3Af&include_inactive=1');
  await api.subscribeBusTopic(sub);
  request('subscribe', 'POST', { action: 'subscribe', ...sub });
  await api.unsubscribeBusTopic(sub);
  request('subscribe', 'POST', { action: 'unsubscribe', ...pair });
  await api.listBusSchedules({ state: 'all', ownerMailboxId: 'task:lunar', targetId: 'spawn:orbit' });
  request('schedule?state=all&owner_mailbox_id=task%3Alunar&target_id=spawn%3Aorbit');
  const schedule = { title: '', body: 'run', rule_kind: 'once', delay_sec: 0, priority: 'urgent',
    max_runs: 1, target_kind: 'direct', target_id: 'spawn:orbit', meta };
  await api.createBusSchedule(schedule);
  request('schedule', 'POST', { action: 'create', ...schedule });
  await api.cancelBusSchedule('once', 'task:lunar');
  request('schedule', 'POST', { action: 'cancel', schedule_id: 'once', owner_mailbox_id: 'task:lunar' });
  const gate = { target_mailbox: 'spawn:orbit', required_facts: ['build=ok'], not_during_presence: ['focus'], wake_prompt: 'run', meta };
  await api.listBusGates({ state: 'armed' });
  request('gates?state=armed');
  await api.createBusGate(gate);
  request('gates', 'POST', gate);
  await api.deleteBusGate('gate/b');
  request('gates/gate%2Fb', 'DELETE');
  await api.signalBusGate({ fact: ' build=ok ', evidence: '🌙'.repeat(500) });
  request('gates/signal', 'POST', { fact: 'build=ok', evidence: '🌙'.repeat(500) });
  await expect(api.signalBusGate({ fact: ' ' })).rejects.toThrow();
  await expect(api.signalBusGate({ fact: 'ok', evidence: '🌙'.repeat(501) })).rejects.toThrow();
  expect(http).toHaveBeenCalledTimes(17);
});

test('Hub and busd errors retain status without reflecting a credential or signature', async () => {
  const fail = (body) => http.mockResolvedValueOnce(new Response(JSON.stringify(body), { status: 400 }));
  fail({ code: 'ERR_INVALID_INPUT', message: 'invalid expression' });
  await expect(api.listBusSchedules()).rejects.toMatchObject({ status: 400, code: 'ERR_INVALID_INPUT', message: expect.stringContaining('invalid expression') });
  fail({ error: 'invalid interval' });
  await expect(api.listBusRSS()).rejects.toMatchObject({ status: 400, message: 'invalid interval' });
  const input = { source_id: 'build', mode: 'inbox', enabled: true, secret_hmac: 'fixture-only' };
  for (const message of [input.secret_hmac, 'sha256=fixture', JSON.stringify(input)]) {
    fail({ message });
    await expect(api.upsertBusWebhook(input)).rejects.toMatchObject({ message: 'HTTP 400' });
  }
  sessionStorage.setItem('orbit.desktopShell', '1');
  expect(webhookURL({ setup: {} }, 'build')).toBe('');
  expect(webhookURL({ setup: { hubOrigin: 'https://orbit.example.ts.net/path?token=omit' } }, 'build'))
    .toBe('https://orbit.example.ts.net/api/hooks/build');
});

test('curfew checks wall time at dispatch, blocks all bus writes and only directory authorization patches', async () => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date(2026, 11, 16, 0, 5));
  store.setState({ curfewCutoff: { ...defaultCurfew, enabled: true } });
  for (const method of ['POST', 'PUT', 'PATCH', 'DELETE']) {
    await expect(apiFetch('/api/v1/bus/actions', { method })).rejects.toMatchObject({ code: 'CURFEW_ACTIVE' });
  }
  await expect(api.updateMachine('mac-node', { allowedRoots: [] })).rejects.toMatchObject({ code: 'CURFEW_ACTIVE' });
  expect(http).not.toHaveBeenCalled();
  await api.getBusPresence();
  await api.updateMachine('mac-node', { displayAlias: 'Test' });
  expect(http).toHaveBeenCalledTimes(2);
  vi.setSystemTime(new Date(2026, 11, 16, 7, 30));
  store.setState({ wsStatus: 'live', hubLatency: 950 });
  await api.deleteBusGate('b');
  request('gates/b', 'DELETE');
  expect(http).toHaveBeenCalledTimes(3);
});

test.each([{ wsStatus: 'reconnecting' }, { hubLatency: null }])('bus writes use HTTP while the WebSocket or latency is pending %j', async (state) => {
  store.setState(state);
  await api.deleteBusGate('a');
  request('gates/a', 'DELETE');
});

test('coasting preview and browser offline state block bus writes before fetch', async () => {
  store.setState({ previewPhase: 'coasting' });
  await expect(api.deleteBusGate('a')).rejects.toMatchObject({ code: 'OFFLINE' });
  store.setState({ previewPhase: null });
  vi.spyOn(navigator, 'onLine', 'get').mockReturnValue(false);
  await expect(api.deleteBusGate('a')).rejects.toMatchObject({ code: 'OFFLINE' });
  expect(http).not.toHaveBeenCalled();
});

test('fixtures keep secrets write-only, and RSS deletion preserves subscriptions, history and cursor holes', async () => {
  const mock = createPreviewApi();
  const hook = await mock.upsertBusWebhook({ source_id: 'other', secret_hmac: 'fixture-only', mode: 'inbox', enabled: true });
  expect(hook).toMatchObject({ has_secret: true, topic_id: 'webhook:other' });
  expect(JSON.stringify(await mock.listBusWebhooks())).not.toContain('fixture-only');
  expect(webhookConfig(hook)).not.toHaveProperty('secret_hmac');
  const before = (await mock.listBusRSS()).sources[0];
  const id = before.source_id;
  const config = rssConfig(before);
  const items = (await mock.listBusSubscriptions({ topicId: before.topic_id })).subscriptions;
  expect(items.map((s) => s.wake_mode)).toEqual(['never', 'always', 'match']);
  for (const enabled of [false, true, false]) {
    expect((await mock.upsertBusRSS({ ...config, enabled })).source).toMatchObject({ enabled, poll_interval_sec: 600 });
  }
  expect((await mock.pollBusRSSNow(id)).results[0]).toMatchObject({ inserted_items: 1, wake_tickets: 2 });
  expect((await mock.pollBusRSSNow(id)).results[0].not_modified).toBe(true);
  expect((await mock.pollBusRSSNow(id)).results[0]).toMatchObject({ fetched_items: 1, inserted_items: 0, wake_tickets: 0 });
  expect((await mock.pollBusRSSNow('weather')).results[0].error).toBeTruthy();
  await mock.deleteBusRSS(id);
  expect((await mock.listBusRSS()).sources.some((s) => s.source_id === id)).toBe(false);
  const snapshot = await mock.getBusBackplane({ includeSettled: true, ticketLimit: 1 });
  expect(snapshot.recentFeedItems[0].topicId).toBe(before.topic_id);
  expect(snapshot.subscriptions.find((s) => s.mailboxId === 'task:cache')).toMatchObject({ cursorSeq: 42, cursorLag: 2 });
  expect(snapshot.counts.pending).toBeGreaterThan(snapshot.wakeTickets.filter((t) => t.state === 'pending').length);
  expect(snapshot.wakeTickets.filter((t) => ['acked', 'skipped'].includes(t.state))).toHaveLength(1);
  expect(http).not.toHaveBeenCalled();
});

test('unavailable sections retain only the last successful projection, and a fresh disabled workspace has no counts', async () => {
  const mock = createPreviewApi();
  const live = await mock.getBusBackplane();
  for (const [preset, mark] of [['normal', null], ['hop', 'needs-you'], ['rss', 'failed'], ['failed', 'failed']]) {
    mock.setBusPreset(preset);
    expect(pipelineMark((await mock.getBusBackplane()).counts)).toBe(mark);
  }
  mock.setBusPreset('partial');
  const partial = retainBusSections(await mock.getBusBackplane(), live);
  expect(partial.subscriptions).toEqual(live.subscriptions);
  expect(partial.mailboxes[0].cursorLag).toBeUndefined();
  mock.setBusPreset('disabled');
  const disabled = await mock.getBusBackplane();
  expect(disabled.wakeTickets).toEqual([]);
  expect(disabled.counts).not.toHaveProperty('pending');
  expect(disabled.wakeGates.length).toBeGreaterThan(0);
  expect(retainBusSections(disabled, partial).retainedAt.subscriptions).toBe(live.sampledAt);
  expect(retainBusSections(disabled, disabled).retainedAt).toEqual({});
  expect(http).not.toHaveBeenCalled();
});

test('preview cron uses the selected time zone and returns a calculated next run, including a DST gap', async () => {
  vi.useFakeTimers();
  const mock = createPreviewApi(Date.UTC(2026, 2, 8, 6, 30));
  const { schedule } = await mock.createBusSchedule({ rule_kind: 'cron', cron_expr: '30 2 * * *', timezone: 'America/New_York',
    target_kind: 'topic', target_id: 'daily:brief', body: 'test', priority: 'normal', max_runs: 0 });
  expect(schedule.next_run_at).toBe(Date.UTC(2026, 2, 9, 6, 30));
  expect((await mock.listBusSchedules()).schedules[0].schedule_id).toBe(schedule.schedule_id);
});
