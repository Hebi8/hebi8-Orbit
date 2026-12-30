// @vitest-environment happy-dom
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { api } from '../src/lib/api';
import { defaultCurfew } from '../src/lib/orbit';
import { createPreviewApi } from '../src/preview/api';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';

let http;
const goalUpdate = { action: 'pivot', goalId: 'goal_initial', title: '收敛上下文连续性', propose: true };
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

test('context goals, inputs, inbox and child requests use the Hub routes and snapshot bounds', async () => {
  const request = (path, body) => {
    const [url, opts] = http.mock.calls.at(-1);
    expect(url).toBe('/api/' + path);
    expect(opts.method).toBe(body ? 'POST' : 'GET');
    if (body) expect(opts.headers.get('X-Orbit-Request')).toBe('1');
    expect(opts.body && JSON.parse(opts.body)).toEqual(body);
  };
  await api.getTaskContextInputs('a/b');
  request('tasks/a%2Fb/context/inputs');
  await api.getTaskGoals('a/b');
  request('tasks/a%2Fb/context/goals');
  await api.updateTaskGoals('a/b', goalUpdate);
  request('tasks/a%2Fb/context/goals', goalUpdate);
  await api.updateTaskGoals('a/b', { action: 'dismiss_proposal' });
  request('tasks/a%2Fb/context/goals', { action: 'dismiss_proposal' });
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
    await expect(workspace.updateTaskGoals('lunar', goalUpdate)).rejects.toMatchObject({ code });
    await expect(workspace.spawnChild('lunar', spawn)).rejects.toMatchObject({ code });
  }
  expect((await mock.getHebi8Inbox()).unreadCount).toBe(3);
  expect((await mock.peekBusMessages({ mailboxId: 'task:spacing' })).remainingUnread).toBe(1);
  expect(http).not.toHaveBeenCalled();
});

test.each([{ wsStatus: 'reconnecting' }, { hubLatency: null }])('HTTP writes proceed while waiting for Hub telemetry %j', async (state) => {
  store.setState(state);
  await api.ackHebi8Inbox(ack);
  await api.updateTaskGoals('lunar', goalUpdate);
  await api.spawnChild('lunar', spawn);
  expect(http).toHaveBeenCalledTimes(3);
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
  await mock.followup('field', { message: 'H+1' });
  const result = await mock.ackHebi8Inbox({ upToSeq: before.maxEventSeq });
  expect(result.unreadCount).toBe(1);
  expect((await mock.getHebi8Inbox()).items[0]).toMatchObject({ taskId: 'field', lastEventSeq: before.maxEventSeq + 1 });
  expect(await mirror()).toMatchObject({ wakeMode: 'never', cursorLag: 1 });
  expect(http).not.toHaveBeenCalled();
});

test('an earlier batch unblocks the row already read beyond its bound and leaves the next event pending', async () => {
  const mock = createPreviewApi();
  await mock.ackHebi8Inbox({ taskIds: ['lunar'], upToSeq: 172 });
  expect(await mock.ackHebi8Inbox({ upToSeq: 171 })).toMatchObject({ upToSeq: 172, unreadCount: 1 });
  const mirror = (await mock.getBusBackplane()).subscriptions.find((s) => s.topicId === 'hebi8:inbox');
  expect(mirror).toMatchObject({ cursorSeq: 45, cursorLag: 1 });
  expect((await mock.getHebi8Inbox()).items[0]).toMatchObject({ taskId: 'field', lastEventSeq: 173 });
});

test('archived and deleted rows leave the mirror prefix without ACKing them or skipping a live zero watermark', async () => {
  const mock = createPreviewApi();
  const mirror = async () => (await mock.getBusBackplane()).subscriptions.find((s) => s.topicId === 'hebi8:inbox');
  await mock.archiveTask('field');
  await mock.deleteTask('tides');
  await mock.followup('context', { message: 'New update' });
  await mock.ackHebi8Inbox({ taskIds: ['context'], upToSeq: 174 });
  expect(await mirror()).toMatchObject({ cursorSeq: 44, cursorLag: 3 });
  await mock.unarchiveTask('field');
  expect(await mirror()).toMatchObject({ cursorSeq: 44, cursorLag: 3 });
  expect((await mock.getHebi8Inbox()).items.find((row) => row.taskId === 'field').hebi8AckSeq).toBe(0);
  await mock.ackHebi8Inbox({ taskIds: ['lunar'], upToSeq: 172 });
  expect(await mirror()).toMatchObject({ cursorSeq: 45, cursorLag: 2 });
  await mock.ackHebi8Inbox({ taskIds: ['field'], upToSeq: 173 });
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
