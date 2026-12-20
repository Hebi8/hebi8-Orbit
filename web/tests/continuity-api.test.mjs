// @vitest-environment happy-dom
import { createHash } from 'node:crypto';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { api } from '../src/lib/api';
import { confirmDecision, decisionKey, humanQuotes, releaseDecision } from '../src/lib/continuity';
import { defaultCurfew } from '../src/lib/orbit';
import { createPreviewApi } from '../src/preview/api';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';

let http;
const decision = { scope: { task: 't' }, ruleId: 'cache', change: 'preserve', effect: { requirement: 'Keep media' } };
const ack = { taskIds: ['cache'], upToSeq: 37 };
const spawn = { goal: 'Check the cache', afterTaskId: 'cache', reviewGate: { adapter: 'agy', maxRounds: 2 } };

beforeEach(() => {
  store.setState({ curfewCutoff: defaultCurfew, curfewActive: false, previewPhase: null, wsStatus: 'live', hubLatency: 12 });
  http = vi.fn(async () => new Response('{}'));
  vi.stubGlobal('fetch', http);
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

test('context, inbox and child requests use the Hub routes and snapshot bounds', async () => {
  const request = (path, body) => {
    const [url, opts] = http.mock.calls.at(-1);
    expect(url).toBe('/api/' + path);
    expect(opts.method).toBe(body ? 'POST' : 'GET');
    if (body) expect(opts.headers.get('X-Orbit-Request')).toBe('1');
    expect(opts.body && JSON.parse(opts.body)).toEqual(body);
  };
  await api.getTaskContextDecisions('a/b');
  request('tasks/a%2Fb/context/decisions');
  await api.recordTaskContextDecision('a/b', decision);
  request('tasks/a%2Fb/context/decisions', decision);
  await api.getTaskContextInputs('a/b');
  request('tasks/a%2Fb/context/inputs');
  await api.getTaskWorkingView('a/b', 'codex');
  request('tasks/a%2Fb/context/working-view?adapter=codex');
  await api.getHebi8Decisions();
  request('hebi8/decisions');
  await api.recordHebi8Decision(decision);
  request('hebi8/decisions', decision);
  await api.getHebi8Inbox();
  request('hebi8/inbox');
  await api.ackHebi8Inbox(ack);
  request('hebi8/inbox/ack', ack);
  await api.ackHebi8Inbox({ upToSeq: 50 });
  request('hebi8/inbox/ack', { upToSeq: 50 });
  await api.spawnChild('a/b', { ...spawn, idempotencyKey: 'one' });
  request('tasks/a%2Fb/children', { ...spawn, idempotencyKey: 'one' });
  expect(http.mock.calls.at(-1)[1].headers.get('Idempotency-Key')).toBe('one');
  http.mockResolvedValueOnce(new Response(JSON.stringify({ turns: [{ state: 'needs_verification' }] })));
  expect(await api.getLatestAttemptState('review')).toBe('needs_verification');
  request('tasks/review/transcript?limit=1');
});

test.each([
  [{ previewPhase: 'umbra' }, 'CURFEW_ACTIVE'],
  [{ curfewActive: true }, 'CURFEW_ACTIVE'],
  [{ previewPhase: 'coasting' }, 'OFFLINE'],
  [{}, 'OFFLINE', false],
])('write guards apply to real and preview transports at dispatch time %j', async (state, code, online = true) => {
  vi.spyOn(navigator, 'onLine', 'get').mockReturnValue(online);
  const mock = createPreviewApi();
  store.setState(state);
  for (const workspace of [api, mock]) {
    await expect(workspace.ackHebi8Inbox(ack)).rejects.toMatchObject({ code });
    await expect(workspace.recordHebi8Decision(decision)).rejects.toMatchObject({ code });
    await expect(workspace.recordTaskContextDecision('lunar', decision)).rejects.toMatchObject({ code });
    await expect(workspace.spawnChild('lunar', spawn)).rejects.toMatchObject({ code });
  }
  expect((await mock.getTaskContextDecisions('lunar')).unverifiedGaps.length).toBe(2);
  expect((await mock.getHebi8Inbox()).unreadCount).toBe(3);
  expect((await mock.getTaskWorkingView('hebi8', 'agy')).totalUnits).toBeLessThanOrEqual(5000);
  expect((await mock.peekBusMessages({ mailboxId: 'task:spacing' })).remainingUnread).toBe(1);
  expect(http).not.toHaveBeenCalled();
});

test.each([{ wsStatus: 'reconnecting' }, { hubLatency: null }])('HTTP writes proceed while waiting for Hub telemetry %j', async (state) => {
  store.setState(state);
  await api.ackHebi8Inbox(ack);
  await api.recordHebi8Decision(decision);
  await api.recordTaskContextDecision('lunar', decision);
  await api.spawnChild('lunar', spawn);
  expect(http).toHaveBeenCalledTimes(4);
});

test('the entire trusted segment uses UTF-8 bytes within the raw input, never a queue item or machine prelude', async () => {
  const mock = createPreviewApi();
  const { inputs } = await mock.getTaskContextInputs('lunar');
  const sources = humanQuotes(inputs);
  expect(sources).toHaveLength(1);
  const [{ inputId, partId, quote }] = sources;
  const input = inputs.find((i) => i.inputId === inputId);
  expect(input.attemptId).toBeTruthy();
  expect(input.parts.find((p) => p.partId === partId)).toMatchObject({ kind: 'human', trusted: true });
  const [start, end] = quote.rangeBytes;
  expect(start).toBeGreaterThan(0);
  expect(end - start).toBeGreaterThan(quote.excerpt.length);
  const raw = Buffer.from(input.rawBody).subarray(start, end);
  expect(raw.toString()).toBe(quote.excerpt);
  expect(createHash('sha256').update(raw).digest('hex')).toBe(quote.sha256);
  const before = await mock.getTaskContextDecisions('lunar');
  const candidate = { ...before.unverifiedGaps[0], authority: 'candidate_unverified', effectiveFrom: 'old', replaces: ['unrelated'] };
  const confirmation = confirmDecision(candidate, before.activeDecisions[0], sources[0]);
  expect(confirmation).toEqual({ ruleId: candidate.ruleId, scope: candidate.scope, change: candidate.change, effect: candidate.effect,
    replaces: [before.activeDecisions[0].id], inputId, partId, quote });
  await expect(mock.recordTaskContextDecision('lunar', { ...confirmation, quote: { ...quote, rangeBytes: [start, end - 1] } }))
    .rejects.toMatchObject({ status: 403 });
  expect(await mock.getTaskContextDecisions('lunar')).toEqual(before);
  const confirmed = await mock.recordTaskContextDecision('lunar', confirmation);
  const after = await mock.getTaskContextDecisions('lunar');
  expect(confirmed).toMatchObject({ authority: 'confirmed_human', effectiveFrom: inputId });
  expect(after.activeDecisions).toEqual([confirmed]);
  expect(after.supersededIds).toEqual([before.activeDecisions[0].id]);
  expect(after.history.slice(0, -1)).toEqual(before.history);
  expect(after.continuity).toEqual(before.continuity);
  expect(http).not.toHaveBeenCalled();
});

test('a turn-one quote settles the gap but only an explicit replacement overrides a later effective rule', async () => {
  const mock = createPreviewApi();
  const { inputs } = await mock.getTaskContextInputs('lunar');
  const [source] = humanQuotes(inputs);
  const [candidate, second] = (await mock.getTaskContextDecisions('lunar')).unverifiedGaps;
  await mock.recordTaskContextDecision('lunar', confirmDecision(second, undefined, source));
  const direct = await mock.recordTaskContextDecision('lunar', confirmDecision(candidate));
  const late = await mock.recordTaskContextDecision('lunar', confirmDecision(candidate, undefined, source));
  const implicit = await mock.getTaskContextDecisions('lunar');
  expect(implicit.unverifiedGaps).toEqual([]);
  expect(implicit.activeDecisions.find((d) => d.ruleId === 'media').id).toBe(direct.id);
  expect(implicit.supersededIds).toContain(late.id);
  const explicit = await mock.recordTaskContextDecision('lunar', confirmDecision(candidate, direct, source));
  const after = await mock.getTaskContextDecisions('lunar');
  expect(after.activeDecisions.find((d) => d.ruleId === 'media')).toEqual(explicit);
  expect(after.supersededIds).toContain(direct.id);
  expect(after.history.slice(0, -1)).toEqual(implicit.history);
  expect(explicit.effectiveFrom).toBe(source.inputId);
});

test('a quoted replacement can name a scoped rule but cannot revoke a sibling or revive a superseded baseline', async () => {
  const mock = createPreviewApi();
  const [source] = humanQuotes((await mock.getTaskContextInputs('lunar')).inputs);
  const record = (req) => mock.recordTaskContextDecision('lunar', req);
  const scoped = await record({ ...decision, ruleId: 'position', scope: { artifact: 'reader', condition: 'mobile' } });
  const sibling = await record({ ...decision, ruleId: 'outline', scope: scoped.scope });
  const baseline = await record({ ...decision, ruleId: 'position', scope: { artifact: 'reader' } });
  const update = await record({ ...decision, ...source, ruleId: 'position', scope: baseline.scope,
    replaces: [scoped.id, sibling.id, baseline.id] });
  const view = await mock.getTaskContextDecisions('lunar');
  expect(view.activeDecisions.slice(-2)).toEqual([sibling, update]);
  expect(view.supersededIds).toEqual([scoped.id, baseline.id]);
  expect(view.unverifiedGaps).toHaveLength(2);
});

test('release uses the normalized rule key and leaves unrelated scopes and the main line intact', async () => {
  const mock = createPreviewApi();
  const main = await mock.getHebi8Decisions();
  const before = await mock.getTaskContextDecisions('lunar');
  const candidate = before.unverifiedGaps[0];
  const scoped = { ...candidate, ruleId: ' MEDIA ', scope: { ...candidate.scope, task: '' } };
  expect(decisionKey(scoped)).toBe(decisionKey(candidate));
  for (const field of ['task', 'condition', 'artifact']) {
    expect(decisionKey({ ...scoped, scope: { ...scoped.scope, [field]: 'other' } })).not.toBe(decisionKey(candidate));
  }
  const request = releaseDecision(candidate, '  End the restriction  ');
  expect(request).toEqual({ ruleId: candidate.ruleId, scope: candidate.scope, change: 'release', effect: { summary: 'End the restriction' } });
  await mock.recordTaskContextDecision('lunar', request);
  const after = await mock.getTaskContextDecisions('lunar');
  expect(after.activeDecisions).toHaveLength(0);
  expect(after.unverifiedGaps).toEqual(before.unverifiedGaps.slice(1));
  expect(after.history).toHaveLength(before.history.length + 1);
  expect(await mock.getHebi8Decisions()).toEqual(main);
  for (const id of ['lunar', 'hebi8', 'spacing']) {
    const view = await mock.getTaskWorkingView(id, 'agy');
    expect(view.totalUnits).toBe(Math.ceil(Buffer.byteLength(view.rendered) / 3));
    expect(view.totalUnits).toBeLessThanOrEqual(view.maxUnits);
    expect(view.maxUnits).toBe(5000);
    expect(view.sections.map((s) => s.budget)).toEqual([300, 500, 700, 750, 550, 400, id === 'spacing' ? 550 : 1800]);
    expect(view.subjectSkippedReason).toBe('native_hook_active');
  }
  expect((await mock.getTaskWorkingView('lunar', 'codex')).subjectUnits).toBeGreaterThan(0);
});

test('row ACKs do not skip earlier feed entries of an unread task, and a batch leaves H+1 unread', async () => {
  const mock = createPreviewApi();
  const mirror = async () => (await mock.getBusBackplane()).subscriptions.find((s) => s.topicId === 'hebi8:inbox');
  const initial = await mirror();
  const before = await mock.getHebi8Inbox();
  const lunar = before.items.find((i) => i.taskId === 'lunar');
  await mock.ackHebi8Inbox({ taskIds: [lunar.taskId], upToSeq: lunar.lastEventSeq });
  expect(await mirror()).toEqual(initial);
  expect((await mock.getHebi8Main()).updatedTopLevelTaskCount).toBe(2);
  await mock.followup('cache', { message: 'H+1' });
  const result = await mock.ackHebi8Inbox({ upToSeq: before.maxEventSeq });
  expect(result.unreadCount).toBe(1);
  expect((await mock.getHebi8Inbox()).items[0]).toMatchObject({ taskId: 'cache', lastEventSeq: before.maxEventSeq + 1 });
  expect(await mirror()).toMatchObject({ wakeMode: 'never', cursorLag: 1 });
  expect(http).not.toHaveBeenCalled();
});

test('an earlier batch unblocks the row already read beyond its bound and leaves the next event pending', async () => {
  const mock = createPreviewApi();
  await mock.ackHebi8Inbox({ taskIds: ['lunar'], upToSeq: 172 });
  expect(await mock.ackHebi8Inbox({ upToSeq: 171 })).toMatchObject({ upToSeq: 172, unreadCount: 1 });
  const mirror = (await mock.getBusBackplane()).subscriptions.find((s) => s.topicId === 'hebi8:inbox');
  expect(mirror).toMatchObject({ cursorSeq: 45, cursorLag: 1 });
  expect((await mock.getHebi8Inbox()).items[0]).toMatchObject({ taskId: 'cache', lastEventSeq: 173 });
});

test('archived and deleted rows leave the mirror prefix without ACKing them or skipping a live zero watermark', async () => {
  const mock = createPreviewApi();
  const mirror = async () => (await mock.getBusBackplane()).subscriptions.find((s) => s.topicId === 'hebi8:inbox');
  await mock.archiveTask('cache');
  await mock.deleteTask('tides');
  await mock.followup('field', { message: 'New update' });
  await mock.ackHebi8Inbox({ taskIds: ['field'], upToSeq: 174 });
  expect(await mirror()).toMatchObject({ cursorSeq: 44, cursorLag: 3 });
  await mock.unarchiveTask('cache');
  expect(await mirror()).toMatchObject({ cursorSeq: 44, cursorLag: 3 });
  expect((await mock.getHebi8Inbox()).items.find((row) => row.taskId === 'cache').hebi8AckSeq).toBe(0);
  await mock.ackHebi8Inbox({ taskIds: ['lunar'], upToSeq: 172 });
  expect(await mirror()).toMatchObject({ cursorSeq: 45, cursorLag: 2 });
  await mock.ackHebi8Inbox({ taskIds: ['cache'], upToSeq: 173 });
  expect(await mirror()).toMatchObject({ cursorSeq: 47, cursorLag: 0 });
});

test('preview distinguishes waiting and fired edges and rejects ineligible predecessors', async () => {
  const mock = createPreviewApi();
  const waiting = await mock.spawnChild('lunar', spawn);
  expect(waiting.dispatched).toBe(false);
  expect(waiting.attempt).toBeUndefined();
  const fast = await mock.spawnChild('lunar', { ...spawn, afterTaskId: 'reviewer', projectId: 'atlas', machineId: 'hub-node' });
  expect(fast.dispatched).toBe(true);
  expect(fast.attempt.machineId).toBe('hub-node');
  const sample = await mock.getBusBackplane();
  expect(sample.wakeupEdges.some((e) => e.toTaskId === waiting.task.taskId)).toBe(true);
  expect(sample.wakeupEdges.some((e) => e.toTaskId === fast.task.taskId)).toBe(false);
  expect(sample.reviewGates.find((g) => g.workerTaskId === waiting.task.taskId)).toMatchObject({ state: 'active', maxRounds: 2 });
  const list = (await mock.listChildren('lunar')).children;
  expect(list.find((c) => c.taskId === fast.task.taskId)).toMatchObject({ afterTaskId: 'reviewer', settlePolicy: 'immediate' });
  for (const afterTaskId of ['serial', 'verify', 'lunar', 'field']) {
    await expect(mock.spawnChild('lunar', { ...spawn, afterTaskId })).rejects.toMatchObject({ status: 400 });
  }
  for (const parent of ['hebi8', 'reviewer', 'archive']) {
    await expect(mock.spawnChild(parent, { goal: 'Invalid' })).rejects.toMatchObject({ status: 400 });
  }
  expect(http).not.toHaveBeenCalled();
});
