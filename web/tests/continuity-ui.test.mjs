// @vitest-environment happy-dom
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider, onlineManager } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { WorkspaceReady } from '../src/hooks/queries';
import { api, ApiError } from '../src/lib/api';
import { defaultCurfew } from '../src/lib/orbit';
import { PAPage } from '../src/pages/PAPage';
import { createPreviewApi } from '../src/preview/api';
import { ChildSessionRow } from '../src/session/ChildSessionRow';
import { RightCard } from '../src/session/RightCard';
import { SessionPage } from '../src/session/SessionPage';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;
const original = { ...api };
let host, root, qc, boot, mock;
const get = (s, el = host) => el.querySelector(s);
const all = (s, el = host) => [...el.querySelectorAll(s)];
const button = (text, el = host) => all('button', el).find((b) => b.textContent.trim() === text);
const label = (name, el = host) => get('[aria-label="' + name + '"]', el);
const tick = (ms = 10) => act(async () => vi.advanceTimersByTimeAsync(ms));
const click = async (target) => {
  await act(async () => target.click());
  await tick();
};
const enterText = (el, text) => act(async () => {
  Object.getOwnPropertyDescriptor(Object.getPrototypeOf(el), 'value').set.call(el, text);
  el.dispatchEvent(new Event('input', { bubbles: true }));
});
const choose = async (name, value) => {
  await click(label(name, get('.child-form')));
  await click(all('[role=menuitemradio]').find((node) => node.textContent === value));
};
const render = async (element, ready = true) => {
  await act(async () => root.render(h(QueryClientProvider, { client: qc },
    h(WorkspaceReady.Provider, { value: ready }, element))));
  await tick();
  await tick();
};
const card = async (id, opts = {}) => render(h(RightCard, {
  key: id, tl: await mock.getTaskTimeline(id), boot, ...opts,
}));
const phase = (previewPhase) => act(async () => store.setState({ previewPhase }));

beforeEach(async () => {
  vi.useFakeTimers();
  vi.spyOn(document, 'hidden', 'get').mockReturnValue(false);
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible');
  vi.stubGlobal('fetch', vi.fn(() => { throw new Error('Unexpected request outside the preview'); }));
  window.history.replaceState(null, '', '/#/');
  localStorage.clear();
  store.setState({ curfewCutoff: defaultCurfew, curfewActive: false, previewPhase: null, wsStatus: 'live',
    hubLatency: 12, seenTasks: {}, rightCardOpen: true, toast: null, review: null });
  mock = createPreviewApi();
  Object.assign(api, mock);
  boot = await api.bootstrap();
  qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  qc.setQueryData(['bootstrap'], boot);
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
});

afterEach(async () => {
  await act(async () => root.unmount());
  onlineManager.setOnline(true);
  qc.clear();
  host.remove();
  expect(fetch).not.toHaveBeenCalled();
  vi.restoreAllMocks();
  Object.assign(api, original);
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

test('non-empty ledger auto-opens with count, verified human quote, retained selection after 403 and refreshed read-only view', async () => {
  const read = vi.spyOn(api, 'getTaskContextDecisions');
  const inputs = vi.spyOn(api, 'getTaskContextInputs');
  const view = vi.spyOn(api, 'getTaskWorkingView');
  const post = vi.spyOn(api, 'recordTaskContextDecision').mockRejectedValueOnce(new ApiError(403, 'ERR_FORBIDDEN', '引文核对失败'));
  const turn = vi.spyOn(api, 'followup');
  await card('cache');
  expect(label('新建协作子会话')).toBeNull();
  expect(read).toHaveBeenCalledExactlyOnceWith('cache');
  const toggle = all('.fsec-toggle').find((b) => b.textContent.includes('生效决策与连续性'));
  expect(toggle.getAttribute('aria-expanded')).toBe('true');
  expect(get('.fsec-cnt', toggle).textContent).toBe('3');
  expect(get('.decision-tier').textContent).toContain('worker → interactive');
  expect(inputs).not.toHaveBeenCalled();
  expect(view).not.toHaveBeenCalled();
  const [active, gap] = all('.decision-rule');
  expect(active.textContent).toContain('保留已加载的图片');
  expect(gap.textContent).toContain('[UNVERIFIED GAP] 未生效');
  await click(button('确认', gap));
  expect(inputs).toHaveBeenCalledExactlyOnceWith('cache');
  expect(get('.rule-impact').textContent).toContain('将取代当前规则');
  await click(get('.decision-editor summary'));
  const quotes = all('.decision-editor input[type=radio]');
  expect(quotes).toHaveLength(2);
  expect(get('.decision-editor').textContent).not.toMatch(/system_delta|尚未派发/);
  await click(quotes[1]);
  await click(button('确认生效'));
  expect(get('[role=alert]').textContent).toContain('引文核对失败');
  expect(quotes[1].checked).toBe(true);
  expect(all('.rule-gap')).toHaveLength(2);
  expect(view).not.toHaveBeenCalled();
  const before = await mock.getTaskContextDecisions('cache');
  const { ruleId, scope, change, effect } = before.unverifiedGaps[0];
  const sent = post.mock.calls[0][1];
  expect(sent).toEqual({ ruleId, scope, change, effect, replaces: [before.activeDecisions[0].id],
    inputId: 'cache-input', partId: 'human', quote: before.activeDecisions[0].quote });
  await click(button('确认生效'));
  expect(post).toHaveBeenLastCalledWith('cache', sent);
  expect(read).toHaveBeenCalledTimes(2);
  expect(view).toHaveBeenCalledExactlyOnceWith('cache', 'agy');
  expect(all('.rule-gap')).toHaveLength(1);
  expect(get('.decision-rule').textContent).toContain('保留图片并恢复阅读位置');
  await click(button('查看工作视图'));
  const drawer = document.querySelector('dialog[open]');
  expect(drawer.textContent).toContain('5000 units');
  expect(drawer.textContent).toContain('native_hook_active');
  expect(drawer.textContent).toContain('保留图片并恢复阅读位置');
  expect(all('.view-budget dd', drawer)).toHaveLength(7);
  expect(turn).not.toHaveBeenCalled();
  expect((await mock.getTaskContextDecisions('cache')).continuity).toEqual(before.continuity);
});

test('empty decision ledger opens via +, auto-generates ruleId with IME guard, and locks collapse/submit while saving', async () => {
  const deferred = Promise.withResolvers();
  const post = vi.spyOn(api, 'recordTaskContextDecision').mockImplementationOnce(async (taskId, req) => {
    await deferred.promise;
    return mock.recordTaskContextDecision(taskId, req);
  });
  await card('field');
  const toggle = all('.fsec-toggle').find((b) => b.textContent.includes('生效决策与连续性'));
  expect(toggle.getAttribute('aria-expanded')).toBe('false');

  await click(label('添加生效决策或边界'));
  expect(toggle.getAttribute('aria-expanded')).toBe('true');
  const form = label('添加生效决策');
  await enterText(label('规则摘要', form), '严禁改动 protocol.ts');

  await act(async () => {
    const summaryEl = label('规则摘要', form);
    summaryEl.dispatchEvent(new Event('compositionstart', { bubbles: true }));
    summaryEl.dispatchEvent(new Event('compositionend', { bubbles: true }));
    const ev = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true });
    summaryEl.dispatchEvent(ev);
    expect(ev.defaultPrevented).toBe(true);
  });
  expect(post).not.toHaveBeenCalled();

  await click(button('保存规则', form));
  expect(post).toHaveBeenCalledOnce();
  // While saving, collapsing or re-submitting is blocked so drafts are never lost on transient errors.
  await click(toggle);
  expect(toggle.getAttribute('aria-expanded')).toBe('true');
  expect(label('规则摘要', label('添加生效决策')).value).toBe('严禁改动 protocol.ts');

  deferred.resolve();
  await tick();
  await tick();
  expect(post.mock.calls[0][1]).toMatchObject({
    change: 'restrict',
    ruleId: 'rule-restrict-protocol-ts',
    scope: { task: 'field' },
    effect: { summary: '严禁改动 protocol.ts' },
  });
  expect(get('.fsec-cnt', toggle).textContent).toBe('1');
});

test('decision creation reuses target scope/ruleId on replace and binds optional human quotes', async () => {
  const post = vi.spyOn(api, 'recordTaskContextDecision');
  await card('lunar');

  await click(label('添加生效决策或边界'));
  const form = label('添加生效决策');
  await click(button('替换', form));
  await enterText(label('规则摘要', form), '改为仅保留缩略图缓存');
  await click(get('.rule-quotes summary', form));
  await click(all('input[type=radio]', form)[1]);
  await click(button('保存规则', form));

  expect(post).toHaveBeenCalledOnce();
  expect(post.mock.calls[0][1]).toMatchObject({
    ruleId: 'media',
    scope: { task: 'lunar', artifact: '图片', condition: '网络切换' },
    change: 'replace',
    effect: { summary: '改为仅保留缩略图缓存' },
    replaces: ['lunar-preserve'],
    inputId: 'lunar-input',
    partId: 'human',
  });
  const after = await mock.getTaskContextDecisions('lunar');
  expect(after.supersededIds).toContain('lunar-preserve');
});

test('same-key release warns about the active rule, preserves the summary on error, and keeps history', async () => {
  const post = vi.spyOn(api, 'recordTaskContextDecision').mockRejectedValueOnce(new Error('暂时失败'));
  await card('lunar');
  await click(button('解除', all('.decision-rule')[1]));
  expect(get('.rule-impact').textContent).toContain('同时解除当前规则');
  expect(get('.rule-impact').textContent).toContain('保留已加载的图片');
  expect(button('确认解除').disabled).toBe(true);
  await enterText(label('解除摘要'), '  解除本次约束  ');
  await click(button('确认解除'));
  expect(label('解除摘要').value).toBe('  解除本次约束  ');
  await click(button('确认解除'));
  expect(post).toHaveBeenLastCalledWith('lunar', { change: 'release', ruleId: 'media',
    scope: { task: 'lunar', artifact: '图片', condition: '网络切换' }, effect: { summary: '解除本次约束' } });
  expect(all('.decision-rule')).toHaveLength(1);
  expect((await mock.getTaskContextDecisions('lunar')).history).toHaveLength(4);
  await click(button('解除'));
  expect(get('.rule-impact')).toBeNull();
});

test('Hebi8 shares the ledger, uses main ID for inputs and view, and never starts a turn', async () => {
  const read = vi.spyOn(api, 'getHebi8Decisions');
  const taskRead = vi.spyOn(api, 'getTaskContextDecisions');
  const inputs = vi.spyOn(api, 'getTaskContextInputs');
  const post = vi.spyOn(api, 'recordHebi8Decision');
  const view = vi.spyOn(api, 'getTaskWorkingView');
  const send = vi.spyOn(api, 'followup');
  const fold = vi.spyOn(api, 'foldHebi8');
  await render(h(PAPage, { boot }));
  expect(read).not.toHaveBeenCalled();
  await click(label('上下文节点树'));
  expect(read).toHaveBeenCalledOnce();
  expect(get('.decision-tier').textContent).toContain('hebi8 · 主线折叠');
  expect(get('.h8-git-scroll [role=treeitem]').textContent).toContain('HEAD');
  await click(button('确认', all('.decision-rule')[2]));
  expect(inputs).toHaveBeenCalledExactlyOnceWith('hebi8');
  await click(button('确认生效'));
  expect(post.mock.calls[0][0]).toEqual({ ruleId: 'offline', scope: { task: 'hebi8', condition: '离线' },
    change: 'restrict', effect: { action: '自动重发提交', allowed: false, why: '恢复连接后由用户决定。' } });
  expect(read).toHaveBeenCalledTimes(2);
  expect(taskRead).not.toHaveBeenCalled();
  expect(view).toHaveBeenCalledWith('hebi8', 'agy');
  expect(send).not.toHaveBeenCalled();
  expect(fold).not.toHaveBeenCalled();
});

test('inbox preserves server ordering and separates navigation, row ACK and batch ACK', async () => {
  const read = vi.spyOn(api, 'getHebi8Inbox');
  const main = vi.spyOn(api, 'getHebi8Main');
  const ack = vi.spyOn(api, 'ackHebi8Inbox');
  const send = vi.spyOn(api, 'followup');
  const brief = vi.spyOn(api, 'paBrief');
  await render(h(PAPage, { boot }));
  expect(get('.h8-inbox')).toBeNull();
  expect(get('.h8-inbox-bar .h8-prompt-bar')).not.toBeNull();
  await click(get('.h8-inbox-toggle'));
  const before = await mock.getHebi8Inbox();
  expect(all('.h8-inbox-title').map((n) => n.textContent)).toEqual(before.items.map((row) => row.title));
  expect(get('.h8-inbox-parent').textContent).toContain('子会话 · 个人 ADE');
  await click(all('.h8-inbox-title')[2]);
  expect(location.hash).toBe('#/t/cache');
  expect(ack).not.toHaveBeenCalled();
  const item = before.items[1];
  await click(get('button', all('.h8-inbox-item')[1]));
  expect(ack).toHaveBeenCalledExactlyOnceWith({ taskIds: [item.taskId], upToSeq: item.lastEventSeq });
  expect(get('.h8-inbox-toggle').textContent).toContain('2');
  await click(button('全部已阅'));
  expect(ack).toHaveBeenLastCalledWith({ upToSeq: before.maxEventSeq });
  expect(get('.h8-inbox-toggle')).toBeNull();
  expect(get('.h8-prompt-bar')).toBeNull();
  expect(read).toHaveBeenCalledTimes(3);
  expect(main).toHaveBeenCalledTimes(3);
  expect(send).not.toHaveBeenCalled();
  expect(brief).not.toHaveBeenCalled();
});

test.each(['umbra', 'coasting'])('inbox and context remain readable with all new writes disabled in %s', async (mode) => {
  await phase(mode);
  await render(h(PAPage, { boot }));
  await click(get('.h8-inbox-toggle'));
  expect(all('.h8-inbox-item')).toHaveLength(3);
  expect(all('.h8-inbox button').every((b) => b.disabled)).toBe(true);
  if (mode === 'umbra') {
    expect(get('.rest-rail')).not.toBeNull();
    expect(get('.h8-prompt-bar')).toBeNull();
  }
  await click(label('上下文节点树'));
  expect(label('添加生效决策或边界')).toBeNull();
  expect(button('确认').disabled).toBe(true);
  expect(button('解除').disabled).toBe(true);
  expect(button('查看工作视图').disabled).toBe(false);
  expect(button('新目标', get('.goal-trail-hd')).disabled).toBe(true);
  await card('lunar');
  expect(label('添加生效决策或边界')).toBeNull();
  expect(label('新建协作子会话').disabled).toBe(true);
});

test('first child uses the worker adapter by default, excludes unsupported roles and never offers a grandchild', async () => {
  const spawn = vi.spyOn(api, 'spawnChild');
  const list = vi.spyOn(api, 'listChildren');
  await render(h(SessionPage, { boot, taskId: 'field' }));
  expect(all('.child-row')).toHaveLength(0);
  await click(label('新建协作子会话'));
  const form = get('.child-form');
  expect(get('select', form)).toBeNull();
  expect(label('前置会话', form)).toBeNull();
  expect(button('创建子会话').disabled).toBe(true);
  await enterText(label('子会话目标'), '   ');
  expect(button('创建子会话').disabled).toBe(true);
  await enterText(label('子会话目标'), '  检查采样文件  ');
  await choose('Agent', 'Codex');
  await click(get('.child-review-toggle input'));
  expect(label('审查 Agent').textContent).toContain('跟随 · Codex');
  expect(label('最多轮数').textContent).toBe('2 轮');
  await click(label('审查 Agent'));
  expect(all('[role=menuitemradio]').map((n) => n.textContent)).toEqual(['跟随 · Codex', 'Antigravity', 'Claude Code', 'Codex']);
  await click(all('[role=menuitemradio]')[0]);
  await click(button('创建子会话'));
  expect(spawn).toHaveBeenCalledExactlyOnceWith('field', { goal: '检查采样文件', projectId: 'notes', machineId: 'hub-node',
    adapter: 'codex', reviewGate: { adapter: 'codex', maxRounds: 2 } });
  expect(list.mock.calls.filter(([id]) => id === 'field').length).toBeGreaterThan(1);
  expect(get('.child-form')).toBeNull();
  expect(get('.child-row').textContent).toContain('检查采样文件');
  expect(get('.child-row').textContent).toContain('审查 R0/2 · 待审查');
  const child = (await mock.listChildren('field')).children[0];
  for (const id of [child.taskId, 'hebi8', 'archive']) {
    await card(id);
    expect(label('新建协作子会话')).toBeNull();
  }
});

test('inline review gate scopes predecessors to eligible siblings and keeps the draft after rejection', async () => {
  const spawn = vi.spyOn(api, 'spawnChild').mockRejectedValueOnce(new Error('前置会话状态已变更'));
  const states = vi.spyOn(api, 'getLatestAttemptState');
  const { children } = await mock.listChildren('lunar');
  const others = [
    { ...children[0], parentTaskId: 'field', taskId: 'foreign', title: 'Foreign' },
    { ...children[0], archivedAt: 123, taskId: 'archived', title: 'Archived' },
    { ...children[0], state: 'failed', taskId: 'failed', title: 'Failed' },
    { ...children[0], state: 'cancelled', taskId: 'cancelled', title: 'Cancelled' },
  ];
  await card('lunar', { childrenList: [...children, ...others] });
  expect(states).not.toHaveBeenCalled();
  await click(label('新建协作子会话'));
  await enterText(label('子会话目标'), '检查门控');
  await choose('项目', 'Tidal Atlas');
  expect(label('执行机器').textContent).toBe('hub-node');
  await click(label('前置会话'));
  expect(states).toHaveBeenCalledWith('verify');
  expect(all('[role=menuitemradio]').map((n) => n.textContent)).toEqual([
    '无前置', 'Blob 不可变本地缓存', '分屏输入基线', '缓存交叉审查',
  ]);
  await click(all('[role=menuitemradio]')[1]);
  expect(get('.child-form').textContent).toContain('跨项目仅传递上下文');
  await click(get('.child-review-toggle input'));
  await choose('审查 Agent', 'Claude Code');
  await choose('审查模型', 'opus');
  await choose('思考深度', 'high');
  await click(label('最多轮数'));
  expect(all('[role=menuitemradio]').map((n) => n.textContent)).toEqual(['1 轮', '2 轮', '3 轮']);
  await click(all('[role=menuitemradio]')[2]);
  await enterText(label('审查标准'), '检查断线重连');
  await click(button('创建子会话'));
  expect(spawn).toHaveBeenCalledExactlyOnceWith('lunar', {
    goal: '检查门控', projectId: 'atlas', machineId: 'hub-node', adapter: 'agy', afterTaskId: 'cache',
    reviewGate: { adapter: 'claude', model: 'opus', effort: 'high', rubric: '检查断线重连', maxRounds: 3 },
  });
  expect(get('[role=alert]').textContent).toContain('前置会话状态已变更');
  await phase('umbra');
  expect(button('创建子会话').disabled).toBe(true);
  await phase(null);
  expect(label('子会话目标').value).toBe('检查门控');
  expect(label('审查标准').value).toBe('检查断线重连');
  await choose('审查 Agent', 'Codex');
  expect(label('审查模型').textContent).toBe('默认');
  expect(label('思考深度').textContent).toBe('默认');
  await click(button('创建子会话'));
  expect(spawn.mock.calls.at(-1)[1].reviewGate).toEqual({ adapter: 'codex', maxRounds: 3, rubric: '检查断线重连' });
  expect(get('.child-form')).toBeNull();
});

test('one trailing mark, durable and live edges, short circuit and exact hop peek without tickets or ACKs', async () => {
  const peek = vi.spyOn(api, 'peekBusMessages');
  const children = (await mock.listChildren('lunar')).children;
  delete children.find((c) => c.taskId === 'serial').afterTaskId;
  const before = await mock.getBusBackplane();
  await card('lunar', { childrenList: children });
  expect(peek).not.toHaveBeenCalled();
  for (const row of all('.child-row')) {
    expect(all('.frow > .smark', row)).toHaveLength(1);
    expect(get('.frow', row).lastElementChild.matches('.smark')).toBe(true);
    expect(get('.frow', row).children).toHaveLength(2);
  }
  expect(host.textContent).toContain('Barrier 1/2 · 短路');
  expect(host.textContent).toContain('审查 R2/2 · 已移交终验');
  const links = all('.child-relations a').map((a) => [a.textContent, a.getAttribute('href')]);
  expect(links).toContainEqual(['after → 缓存交叉审查', '#/t/reviewer']);
  expect(links).toContainEqual(['after → Blob 不可变本地缓存', '#/t/cache']);
  expect(links).toContainEqual(['审查 R1/2 · 审查中', '#/t/reviewer']);
  expect(host.textContent).not.toContain('消息板');
  expect(get('[data-child-token-usage]')).toBeNull();
  const cacheRow = all('.child-row').find((row) => get('.frow .ell', row)?.textContent === 'Blob 不可变本地缓存');
  const toggle = button('未读直达 1 · 查看', cacheRow);
  await click(toggle);
  expect(peek).toHaveBeenCalledExactlyOnceWith({ mailboxId: 'task:cache', afterSeq: 0, limit: 20 });
  expect(get('.child-peek').textContent).toContain('请核对分屏中的图片');
  await click(toggle);
  expect(get('.child-peek')).toBeNull();
  await click(button('Hop-TTL 熔断 · 查看'));
  expect(peek).toHaveBeenLastCalledWith({ mailboxId: 'task:spacing', msgId: 'spacing-1' });
  expect(get('.child-peek').textContent).toContain('静默');
  const after = await mock.getBusBackplane();
  for (const key of ['mailboxes', 'wakeTickets', 'subscriptions', 'counts']) expect(after[key]).toEqual(before[key]);
});

test('offline submission fails immediately without resuming on reconnect', async () => {
  const ack = vi.spyOn(api, 'ackHebi8Inbox');
  await render(h(PAPage, { boot }));
  await click(get('.h8-inbox-toggle'));
  const network = vi.spyOn(navigator, 'onLine', 'get').mockReturnValue(false);
  onlineManager.setOnline(false);
  await click(button('全部已阅'));
  expect(ack).toHaveBeenCalledOnce();
  expect(qc.getMutationCache().getAll().some((m) => m.state.isPaused)).toBe(false);
  expect(get('.h8-inbox [role=alert]').textContent).toContain('连接已中断');
  network.mockReturnValue(true);
  await act(async () => onlineManager.setOnline(true));
  await tick(1000);
  expect(ack).toHaveBeenCalledOnce();
  expect((await mock.getHebi8Inbox()).unreadCount).toBe(3);
});

test('viewing and confirming a worker gap never promotes it or sends a prompt', async () => {
  const followup = vi.spyOn(api, 'followup');
  const before = await mock.getTaskTimeline('spacing');
  await card('spacing');
  expect(get('.decision-tier').textContent).toContain('worker · 原生压缩');
  const last = all('.decision-rule').at(-1);
  await click(button('确认', last));
  await click(button('确认生效'));
  expect(get('.decision-tier').textContent).toContain('worker · 原生压缩');
  expect((await mock.getTaskContextDecisions('spacing')).continuity.promotedFromTier).toBeUndefined();
  expect((await mock.getTaskTimeline('spacing')).attempts).toEqual(before.attempts);
  expect(followup).not.toHaveBeenCalled();
});

test('RightCard shows active/attention children plus latest 3 settled children by default and toggles older completed rows', async () => {
  const baseChild = (overrides) => ({
    taskId: 'c-base',
    projectId: 'orbit',
    parentTaskId: 'lunar',
    title: 'Base',
    goal: 'Goal',
    state: 'done',
    deliveryCount: 0,
    attemptCount: 1,
    openApprovalCount: 0,
    version: 1,
    readyVersion: 1,
    seenReadyVersion: 1,
    createdAt: 1000,
    updatedAt: 1000,
    tokenUsage: { input: 5000, output: 300 },
    ...overrides,
  });

  const children = [
    baseChild({ taskId: 'c-run', title: 'Live Worker', state: 'running', activeAttemptId: 'att-run', updatedAt: 100 }),
    baseChild({ taskId: 'c-fail', title: 'Failed Worker', state: 'failed', updatedAt: 200 }),
    baseChild({ taskId: 'spacing', title: 'Alerted Worker', state: 'done', updatedAt: 300 }),
    baseChild({ taskId: 'c-s1', title: 'Done Oldest', state: 'done', createdAt: 100, updatedAt: 1000 }),
    baseChild({ taskId: 'c-s2', title: 'Done Newest', state: 'done', createdAt: 500, updatedAt: 5000 }),
    baseChild({ taskId: 'c-s3', title: 'Done Tie Older', state: 'done', createdAt: 300, updatedAt: 3000 }),
    baseChild({ taskId: 'c-s4', title: 'Done Tie Newer', state: 'done', createdAt: 400, updatedAt: 3000 }),
    baseChild({ taskId: 'c-s5', title: 'Done Second Oldest', state: 'done', createdAt: 200, updatedAt: 2000 }),
  ];

  await card('lunar', { childrenList: children });
  const subsToggle = all('.fsec-toggle').find((b) => b.textContent.includes('协作子会话'));
  expect(get('.fsec-cnt', subsToggle).textContent).toBe('8');
  expect(host.textContent).not.toContain('消息板');
  expect(get('[data-child-token-usage]')).toBeNull();

  const defaultTitles = all('.child-row .frow .ell').map((el) => el.textContent);
  expect(defaultTitles).toEqual([
    'Alerted Worker',
    'Failed Worker',
    'Live Worker',
    'Done Newest',
    'Done Tie Newer',
    'Done Tie Older',
  ]);
  const expandBtn = button('展开更早 2 个已完成');
  expect(expandBtn).not.toBeNull();
  expect(expandBtn.getAttribute('aria-expanded')).toBe('false');

  await click(expandBtn);
  const expandedTitles = all('.child-row .frow .ell').map((el) => el.textContent);
  expect(expandedTitles).toEqual([
    'Alerted Worker',
    'Failed Worker',
    'Live Worker',
    'Done Newest',
    'Done Tie Newer',
    'Done Tie Older',
    'Done Second Oldest',
    'Done Oldest',
  ]);
  const collapseBtn = button('收起更早已完成');
  expect(collapseBtn).not.toBeNull();
  expect(collapseBtn.getAttribute('aria-expanded')).toBe('true');

  // Switching to another task resets the expanded state.
  await click(collapseBtn);
  expect(all('.child-row')).toHaveLength(6);
  await click(button('展开更早 2 个已完成'));
  expect(all('.child-row')).toHaveLength(8);
  await render(h(RightCard, {
    tl: await mock.getTaskTimeline('field'),
    boot,
    childrenList: children.map((c) => ({ ...c, parentTaskId: 'field' })),
  }));
  expect(all('.child-row')).toHaveLength(6);
  expect(button('展开更早 2 个已完成').getAttribute('aria-expanded')).toBe('false');
});

test('ChildSessionRow does not mark settled escalated workers as needs-you, while preserving needs-you for open hop-TTL alerts', async () => {
  const settledWorker = {
    taskId: 'c-esc',
    projectId: 'orbit',
    parentTaskId: 'lunar',
    title: 'Escalated Worker',
    goal: 'Finish implementation',
    state: 'done',
    deliveryCount: 1,
    attemptCount: 2,
    openApprovalCount: 0,
    version: 2,
    readyVersion: 2,
    seenReadyVersion: 2,
    createdAt: 1000,
    updatedAt: 2000,
    tokenUsage: { input: 12000, output: 800 },
  };
  const baseSample = {
    mailboxes: [],
    wakeupEdges: [],
    barriers: [],
    subscriptions: [],
    schedules: [],
    wakeGates: [],
    recentFeedItems: [],
    wakeTickets: [],
    reviewGates: [{
      parentTaskId: 'lunar',
      workerTaskId: 'c-esc',
      adapter: 'codex',
      currentRound: 2,
      maxRounds: 2,
      state: 'escalated',
      updatedAt: 2000,
    }],
    recentAlerts: [],
  };

  await render(h(ChildSessionRow, {
    child: settledWorker,
    siblings: [settledWorker],
    sample: baseSample,
    mark: null,
    onOpen: vi.fn(),
  }));
  expect(host.textContent).toContain('审查 R2/2 · 已移交终验');
  expect(get('[data-child-token-usage]')).toBeNull();
  expect(get('[data-status-mark="needs-you"]')).toBeNull();
  expect(get('.smark').getAttribute('data-status-mark')).toBeNull();

  await render(h(ChildSessionRow, {
    child: settledWorker,
    siblings: [settledWorker],
    sample: {
      ...baseSample,
      recentAlerts: [{
        seq: 99,
        taskId: 'c-esc',
        alertKey: 'hop-c-esc',
        reason: 'hop_ttl_circuit_breaker',
        title: '自动跳数熔断',
        summary: '已触发跳数熔断',
        msgIds: ['m-1'],
        open: true,
        createdAt: 2100,
      }],
    },
    mark: null,
    onOpen: vi.fn(),
  }));
  expect(get('[data-status-mark="needs-you"]')).not.toBeNull();
});
