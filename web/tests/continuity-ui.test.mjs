// @vitest-environment happy-dom
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider, onlineManager } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { WorkspaceReady } from '../src/hooks/queries';
import { collectInvalidations, useRealtimeSync } from '../src/hooks/useRealtimeSync';
import { api } from '../src/lib/api';
import { defaultCurfew } from '../src/lib/orbit';
import { PAPage } from '../src/pages/PAPage';
import { PipelinesPage } from '../src/pages/PipelinesPage';
import { SettingsCompanionSection } from '../src/pages/settings/SettingsCompanionSection';
import { createPreviewApi } from '../src/preview/api';
import { ChildSessionRow } from '../src/session/ChildSessionRow';
import { RightCard } from '../src/session/RightCard';
import { SessionPage } from '../src/session/SessionPage';
import { TaskSubscriptionBell } from '../src/session/TaskSubscriptionBell';
import { Turn } from '../src/session/Turn';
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

test('RightCard mounts GoalTrailPanel at top for top-level non-PA sessions only and omits retired decision ledger', async () => {
  await card('lunar');
  const fcard = get('.fcard');
  expect(fcard.firstElementChild?.classList.contains('goal-trail-panel')).toBe(true);
  expect(fcard.textContent).toContain('切换网络时，让我能接着读刚才的内容。');
  expect(fcard.textContent).not.toContain('生效决策与连续性');
  expect(fcard.textContent).not.toContain('查看工作视图');

  await card('cache');
  expect(get('.goal-trail-panel')).toBeNull();
  expect(label('新建协作子会话')).toBeNull();

  await card('hebi8');
  expect(get('.goal-trail-panel')).toBeNull();
});

test('Hebi8 keeps GoalTrailPanel in desk drawer without decision ledger or working-view modal', async () => {
  const send = vi.spyOn(api, 'followup');
  const fold = vi.spyOn(api, 'foldHebi8');
  await render(h(PAPage, { boot }));
  await click(label('书桌'));
  expect(get('.h8-desk-drawer .goal-trail-panel')).not.toBeNull();
  expect(get('.h8-git-scroll [role=treeitem]').textContent).toContain('HEAD');
  expect(host.textContent).not.toContain('生效决策与连续性');
  expect(host.textContent).not.toContain('查看工作视图');
  expect(send).not.toHaveBeenCalled();
  expect(fold).not.toHaveBeenCalled();
});

test('right-dock desk mailbox tier handles badge, Escape, unread/read switch, row/batch ACK and alert resolve', async () => {
  const read = vi.spyOn(api, 'getHebi8Inbox');
  const main = vi.spyOn(api, 'getHebi8Main');
  const ack = vi.spyOn(api, 'ackHebi8Inbox');
  const resolveAlert = vi.spyOn(api, 'resolveBusAlert');
  const send = vi.spyOn(api, 'followup');
  const brief = vi.spyOn(api, 'paBrief');
  await render(h(PAPage, { boot }));

  // No dynamic prompt/inbox bar above composer, zero legacy separate mailbox/tree buttons; single top-right desk toggle starts closed.
  expect(get('.h8-prompt-bar')).toBeNull();
  expect(get('.h8-inbox-bar')).toBeNull();
  expect(get('.h8-desk-drawer')).toBeNull();
  expect(label('信箱')).toBeNull();
  expect(label('上下文节点树')).toBeNull();
  const before = await mock.getHebi8Inbox({ all: true });
  const initialUnread = before.items.filter((row) => row.lastEventSeq > row.hebi8AckSeq);
  const initialRead = before.items.filter((row) => row.lastEventSeq <= row.hebi8AckSeq);
  expect(initialUnread.map((r) => r.taskId)).toEqual(['tides', 'lunar', 'field']);
  expect(initialRead.map((r) => r.taskId)).toEqual(['context']);
  expect(before.items.some((r) => r.taskId === 'cache' || r.taskId === 'hebi8-probe')).toBe(false);
  expect(before.alerts?.filter((a) => a.open)).toHaveLength(3);
  expect(read).toHaveBeenCalledWith({ all: true });

  const deskBtn = label('书桌');
  expect(deskBtn.getAttribute('aria-pressed')).toBe('false');
  expect(get('.h8-inbox-badge', deskBtn).textContent).toBe('6');

  // Open desk drawer, verify mailbox + tree tiers co-exist cleanly and Escape closes it.
  await click(deskBtn);
  expect(deskBtn.getAttribute('aria-pressed')).toBe('true');
  expect(get('.h8-desk-drawer')).not.toBeNull();
  expect(get('[data-mailbox-section="true"]')).not.toBeNull();
  expect(get('.h8-git-scroll')).not.toBeNull();
  await act(async () => {
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
  });
  await tick();
  expect(get('.h8-desk-drawer')).toBeNull();
  expect(deskBtn.getAttribute('aria-pressed')).toBe('false');
  await click(deskBtn);

  // Verify unread server ordering, zero unsubscribed/PA child sessions in mailbox list, and recent-read tab switch.
  const mailboxSec = () => get('[data-mailbox-section="true"]');
  expect(all('.h8-inbox-item .h8-inbox-title', mailboxSec()).map((n) => n.textContent)).toEqual(initialUnread.map((row) => row.title));
  expect(get('.h8-mailbox-list', mailboxSec()).textContent).not.toContain('Blob 不可变本地缓存');
  expect(get('.h8-mailbox-list', mailboxSec()).textContent).not.toContain('核对弱网缓存与分屏测试');
  const readTab = all('[role="tab"]', mailboxSec()).find((t) => t.textContent.includes('最近已读'));
  const unreadTab = all('[role="tab"]', mailboxSec()).find((t) => t.textContent.includes('未读'));
  await click(readTab);
  expect(all('.h8-inbox-item .h8-inbox-title', mailboxSec()).map((n) => n.textContent)).toEqual(initialRead.map((row) => row.title));
  expect(get('.h8-mailbox-list', mailboxSec()).textContent).not.toContain('Blob 不可变本地缓存');
  expect(all('.h8-inbox-item button', mailboxSec())).toHaveLength(0);
  await click(unreadTab);

  // Title link navigates without implicit ACK.
  await click(all('.h8-inbox-item .h8-inbox-title', mailboxSec())[2]);
  expect(location.hash).toBe('#/t/field');
  expect(ack).not.toHaveBeenCalled();

  // Single-row ACK marks one item read and moves it to 最近已读.
  const middle = initialUnread[1];
  await click(get('button', all('.h8-inbox-item', mailboxSec())[1]));
  expect(ack).toHaveBeenCalledExactlyOnceWith({ taskIds: [middle.taskId], upToSeq: middle.lastEventSeq });
  expect(get('.h8-inbox-badge', deskBtn).textContent).toBe('5');
  await click(readTab);
  expect(all('.h8-inbox-item .h8-inbox-title', mailboxSec()).map((n) => n.textContent)).toContain(middle.title);
  await click(unreadTab);

  // One-click 消除 resolves an open bus alert inside the desk mailbox tier and syncs bootstrap.openInboxItems.
  expect(boot.openInboxItems.filter((i) => i.category === 'approval_pending')).toHaveLength(1);
  expect(boot.openInboxItems.filter((i) => i.category === 'task_blocked').map((i) => i.refId)).toEqual([
    'hop-spacing', 'hop-lunar', 'dead-cache',
  ]);
  expect(all('.h8-mailbox-alert', mailboxSec())).toHaveLength(3);
  await click(get('button', all('.h8-mailbox-alert', mailboxSec())[0]));
  expect(resolveAlert).toHaveBeenCalledExactlyOnceWith({ alertKey: 'hop-spacing' });
  expect(all('.h8-mailbox-alert', mailboxSec())).toHaveLength(2);
  expect(get('.h8-inbox-badge', deskBtn).textContent).toBe('4');
  const afterFirstResolveBoot = await mock.bootstrap();
  expect(afterFirstResolveBoot.openInboxItems.filter((i) => i.category === 'approval_pending')).toHaveLength(1);
  expect(afterFirstResolveBoot.openInboxItems.filter((i) => i.category === 'task_blocked').map((i) => i.refId)).toEqual([
    'hop-lunar', 'dead-cache',
  ]);

  // Batch ACK clears remaining unread items; resolving remaining alerts leaves the header button pure blank.
  await click(button('全部已阅'));
  expect(ack).toHaveBeenLastCalledWith({ upToSeq: before.maxEventSeq });
  expect(button('全部已阅').disabled).toBe(true);
  expect(all('.h8-inbox-item', mailboxSec())).toHaveLength(0);
  expect(get('.h8-inbox-badge', deskBtn).textContent).toBe('2');
  await click(get('button', all('.h8-mailbox-alert', mailboxSec())[0]));
  await click(get('button', all('.h8-mailbox-alert', mailboxSec())[0]));
  expect(all('.h8-mailbox-alert', mailboxSec())).toHaveLength(0);
  expect(get('.h8-inbox-badge', deskBtn)).toBeNull();
  expect(get('[data-status-mark]', deskBtn)).toBeNull();
  const afterAllResolveBoot = await mock.bootstrap();
  expect(afterAllResolveBoot.openInboxItems.filter((i) => i.category === 'approval_pending')).toHaveLength(1);
  expect(afterAllResolveBoot.openInboxItems.filter((i) => i.category === 'task_blocked')).toEqual([]);
  expect(read.mock.calls.length).toBeGreaterThanOrEqual(3);
  expect(main.mock.calls.length).toBeGreaterThanOrEqual(3);
  expect(send).not.toHaveBeenCalled();
  expect(brief).not.toHaveBeenCalled();
});

test.each(['umbra', 'coasting'])('desk drawer and context remain readable with all writes disabled in %s', async (mode) => {
  await phase(mode);
  await render(h(PAPage, { boot }));
  expect(get('.h8-prompt-bar')).toBeNull();
  expect(get('.h8-inbox-bar')).toBeNull();
  if (mode === 'umbra') {
    expect(get('.rest-rail')).not.toBeNull();
  }
  await click(label('书桌'));
  const desk = get('.h8-desk-drawer');
  expect(desk).not.toBeNull();
  const mailbox = get('[data-mailbox-section="true"]', desk);
  expect(mailbox).not.toBeNull();
  expect(all('.h8-inbox-item', mailbox)).toHaveLength(3);
  expect(all('.h8-mailbox-alert', mailbox)).toHaveLength(3);
  expect(button('全部已阅', desk).disabled).toBe(true);
  expect(all('.h8-inbox-item button', mailbox).every((b) => b.disabled)).toBe(true);
  expect(all('.h8-mailbox-alert button', mailbox).every((b) => b.disabled)).toBe(true);
  expect(label('关闭书桌', desk).disabled).toBe(false);
  const readTab = all('[role="tab"]', mailbox).find((t) => t.textContent.includes('最近已读'));
  await click(readTab);
  expect(all('.h8-inbox-item', mailbox)).toHaveLength(1);
  expect(button('新目标', get('.goal-trail-hd', desk)).disabled).toBe(true);
  await card('lunar');
  expect(button('新目标', get('.goal-trail-hd')).disabled).toBe(true);
  expect(label('新建协作子会话').disabled).toBe(true);
});

test('Hebi8 desk stays default-closed, isolates PA subs globally, conditionally shows wakeups, and opens subs into split drawer from desk and run inspector', async () => {
  // 1. Global isolation: preview PA child `hebi8-probe` never leaks into bootstrap, listAllTasks, or project lists.
  expect(boot.activeTasks.some((t) => t.taskId === 'hebi8-probe')).toBe(false);
  expect((await mock.listAllTasks()).some((t) => t.taskId === 'hebi8-probe')).toBe(false);
  expect((await mock.listProjectTasks('orbit')).some((t) => t.taskId === 'hebi8-probe')).toBe(false);

  // 2. Cold mount: desk is closed by default with single top-right button.
  await render(h(PAPage, { boot }));
  expect(get('.h8-desk-drawer')).toBeNull();
  expect(label('书桌')).not.toBeNull();
  expect(label('信箱')).toBeNull();
  expect(label('上下文节点树')).toBeNull();

  // 3. Open desk: 手头委派, 信箱, and 脉络与节点树 are rendered; 定时与唤醒 is omitted when 0 non-system wakeups exist.
  await click(label('书桌'));
  const desk = get('.h8-desk-drawer');
  expect(desk).not.toBeNull();
  const tierTitles = () => all('.fsec-toggle', get('.h8-desk-drawer')).map((b) => b.textContent);
  expect(tierTitles().some((t) => t.includes('手头委派'))).toBe(true);
  expect(tierTitles().some((t) => t.includes('信箱'))).toBe(true);
  expect(tierTitles().some((t) => t.includes('脉络与节点树'))).toBe(true);
  expect(tierTitles().some((t) => t.includes('定时与唤醒'))).toBe(false);

  // Verify PA sub row keeps strict 2-child .frow DOM contract and shows target project in .child-relations.
  const subRow = get('.child-row', desk);
  expect(subRow).not.toBeNull();
  expect(get('.frow', subRow).children).toHaveLength(2);
  expect(get('.frow', subRow).lastElementChild.matches('.smark')).toBe(true);
  expect(get('.frow .ell', subRow).textContent).toBe('核对弱网缓存与分屏测试');
  expect(get('.child-relations', subRow).textContent).toContain('hebi8-Orbit');

  // 4. Clicking a sub in 书桌 opens ChildSessionDrawer split view with 返回书桌 button returning cleanly to 书桌.
  await click(get('.frow', subRow));
  expect(get('.sess.has-child-drawer')).not.toBeNull();
  expect(get('.sub-drawer')).not.toBeNull();
  expect(get('.sub-switcher-ttl').textContent).toBe('核对弱网缓存与分屏测试');
  expect(get('.sub-drawer').textContent).toContain('只读核查结论');
  expect(get('.sub-drawer .composer textarea')).not.toBeNull();

  // Narrow-viewport Escape layering: opening mobile Composer config dialog inside sub-drawer yields 1st Esc to dialog,
  // keeping sub-drawer open; 2nd Esc closes sub-drawer cleanly.
  const tuneBtn = get('.sub-drawer button.composer-mobile-tune[aria-label="会话运行配置"]');
  expect(tuneBtn).not.toBeNull();
  await click(tuneBtn);
  expect(document.body.querySelector('[role="dialog"][aria-label="会话运行配置"]')).not.toBeNull();
  await act(async () => {
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
  });
  await tick();
  expect(document.body.querySelector('[role="dialog"][aria-label="会话运行配置"]')).toBeNull();
  expect(get('.sub-drawer')).not.toBeNull();
  await act(async () => {
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
  });
  await tick();
  expect(get('.sub-drawer')).toBeNull();

  // Re-open sub from 书桌 and verify 返回书桌 returns directly to 书桌.
  await click(label('书桌'));
  await click(get('.child-row .frow', get('.h8-desk-drawer')));
  const backBtn = label('返回书桌');
  expect(backBtn).not.toBeNull();
  await click(backBtn);
  expect(get('.h8-desk-drawer')).not.toBeNull();
  expect(get('.sub-drawer')).toBeNull();

  // 5. Collapse inner tier and remount PAPage: desk itself starts closed (never persisted open), inner collapse persists.
  const inboxToggle = all('.fsec-toggle', get('.h8-desk-drawer')).find((b) => b.textContent.includes('信箱'));
  await click(inboxToggle);
  expect(inboxToggle.getAttribute('aria-expanded')).toBe('false');
  await render(null);
  await render(h(PAPage, { boot }));
  expect(get('.h8-desk-drawer')).toBeNull();
  await click(label('书桌'));
  const persistedInboxToggle = all('.fsec-toggle', get('.h8-desk-drawer')).find((b) => b.textContent.includes('信箱'));
  expect(persistedInboxToggle.getAttribute('aria-expanded')).toBe('false');
  await click(label('关闭书桌'));
  expect(get('.h8-desk-drawer')).toBeNull();

  // 6. Clicking a sub inside Turn #1 查看运行 (Hebi8RunInspector) opens ChildSessionDrawer split view without 返回书桌.
  await click(get('#turn-hebi8-a1 button.pa-run-btn'));
  const inspector = get('.h8-run-inspector');
  expect(inspector).not.toBeNull();
  const inspChildBtn = get('button.h8-run-child-btn', inspector);
  expect(inspChildBtn).not.toBeNull();
  expect(inspChildBtn.textContent).toContain('核对弱网缓存与分屏测试');
  await click(inspChildBtn);
  expect(get('.sess.has-child-drawer')).not.toBeNull();
  expect(get('.sub-drawer .sub-switcher-ttl').textContent).toBe('核对弱网缓存与分屏测试');
  expect(label('返回书桌')).toBeNull();
  await click(label('关闭分屏'));
  expect(get('.sub-drawer')).toBeNull();

  // 7. Conditional 定时与唤醒: ignores waking system topics (hebi8:inbox / workspace:presence) and appears for real schedules.
  const baseBackplane = await mock.getBusBackplane();
  vi.spyOn(api, 'getBusBackplane').mockResolvedValue({
    ...baseBackplane,
    subscriptions: [
      ...baseBackplane.subscriptions,
      { mailboxId: 'task:hebi8', topicId: 'hebi8:inbox', cursorSeq: 1, cursorLag: 0, wakeMode: 'always', wakeFilter: '' },
      { mailboxId: 'task:hebi8', topicId: 'workspace:presence', cursorSeq: 1, cursorLag: 0, wakeMode: 'always', wakeFilter: '' },
    ],
  });
  await qc.invalidateQueries({ queryKey: ['bus'] });
  await tick();
  await click(label('书桌'));
  expect(tierTitles().some((t) => t.includes('定时与唤醒'))).toBe(false);

  api.getBusBackplane.mockResolvedValue({
    ...baseBackplane,
    schedules: [
      ...baseBackplane.schedules,
      {
        scheduleId: 'sc-hebi8-daily',
        ownerMailboxId: 'task:hebi8',
        targetKind: 'direct',
        targetId: 'task:hebi8',
        ruleKind: 'cron',
        cronExpr: '0 9 * * *',
        timezone: 'Asia/Tokyo',
        priority: 'normal',
        title: '每日晨间汇总',
        body: '整理工作区待办',
        state: 'active',
        nextRunAt: Date.now() + 3_600_000,
        runCount: 0,
        maxRuns: 0,
      },
    ],
  });
  await qc.invalidateQueries({ queryKey: ['bus'] });
  await tick();
  expect(tierTitles().some((t) => t.includes('定时与唤醒'))).toBe(true);
  expect(get('.h8-desk-drawer').textContent).toContain('每日晨间汇总');
  expect(get('.h8-desk-drawer').textContent).not.toContain('hebi8:inbox');

  // 8. When inbox badge is 0 and a Hebi8 sub is running, top-right 书桌 button displays StatusMark instead of numeric badge.
  vi.spyOn(api, 'getHebi8Inbox').mockResolvedValue({ items: [], alerts: [], unreadCount: 0, maxEventSeq: 0 });
  const liveSub = {
    ...(await mock.listChildren('hebi8')).children[0],
    state: 'running',
    activeAttemptId: 'hebi8-probe-a2',
  };
  vi.spyOn(api, 'listChildren').mockResolvedValue({ parentTaskId: 'hebi8', children: [liveSub] });
  await qc.invalidateQueries({ queryKey: ['hebi8-inbox'] });
  await qc.invalidateQueries({ queryKey: ['task-children', 'hebi8'] });
  await tick();
  const deskBtn = label('书桌');
  expect(get('.h8-inbox-badge', deskBtn)).toBeNull();
  expect(get('[data-status-mark="running"]', deskBtn)).not.toBeNull();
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
  expect(all('[role=menuitemradio]').map((n) => n.textContent)).toEqual(['跟随 · Codex', 'Antigravity', 'Claude Code', 'Codex', 'OpenCode', 'Pi']);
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
  await click(label('书桌'));
  const network = vi.spyOn(navigator, 'onLine', 'get').mockReturnValue(false);
  onlineManager.setOnline(false);
  await click(button('全部已阅'));
  expect(ack).toHaveBeenCalledOnce();
  expect(qc.getMutationCache().getAll().some((m) => m.state.isPaused)).toBe(false);
  expect(get('[data-mailbox-section="true"] [role=alert]').textContent).toContain('连接已中断');
  network.mockReturnValue(true);
  await act(async () => onlineManager.setOnline(true));
  await tick(1000);
  expect(ack).toHaveBeenCalledOnce();
  expect((await mock.getHebi8Inbox()).unreadCount).toBe(3);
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

test('pipelines Mailboxes resolves open bus alerts in one click and disables resolve in umbra and coasting', async () => {
  const resolveSpy = vi.spyOn(api, 'resolveBusAlert');
  await render(h(PipelinesPage, { boot, view: 'backplane' }));
  const alertsBefore = all('.pipe-alert');
  expect(alertsBefore).toHaveLength(3);
  expect(alertsBefore.every((el) => button('消除', el) && !button('消除', el).disabled)).toBe(true);

  await click(button('消除', alertsBefore[0]));
  expect(resolveSpy).toHaveBeenCalledExactlyOnceWith({ alertKey: 'hop-spacing' });
  const alertsAfter = all('.pipe-alert');
  expect(alertsAfter[0].textContent).toContain('已解除');
  expect(button('消除', alertsAfter[0])).toBeUndefined();
  expect(all('.pipe-alert button').filter((b) => b.textContent.trim() === '消除')).toHaveLength(2);
  const syncedBoot = await mock.bootstrap();
  expect(syncedBoot.openInboxItems.filter((i) => i.category === 'approval_pending')).toHaveLength(1);
  expect(syncedBoot.openInboxItems.filter((i) => i.category === 'task_blocked').map((i) => i.refId)).toEqual([
    'hop-lunar', 'dead-cache',
  ]);

  for (const mode of ['umbra', 'coasting']) {
    await phase(mode);
    const remaining = all('.pipe-alert button').filter((b) => b.textContent.trim() === '消除');
    expect(remaining).toHaveLength(2);
    expect(remaining.every((b) => b.disabled)).toBe(true);
  }
});

test('companion wakeBatchThreshold, subscription bell invalidation, and WS companion/bus/notify sync stay consistent', async () => {
  const updateSpy = vi.spyOn(api, 'updateCompanionSettings');
  const onRefreshAll = vi.fn();
  await render(h(SettingsCompanionSection, {
    companionSettings: { displayName: 'Hebi8', wakeBatchThreshold: 3 },
    onRefreshAll,
  }));
  const batchInput = label('监听攒批阈值');
  const saveBatchBtn = label('保存监听攒批阈值');
  expect(batchInput.value).toBe('3');
  expect(saveBatchBtn.disabled).toBe(true);

  await enterText(batchInput, '0');
  expect(saveBatchBtn.disabled).toBe(true);
  await enterText(batchInput, '21');
  expect(saveBatchBtn.disabled).toBe(true);
  await enterText(batchInput, '5');
  expect(saveBatchBtn.disabled).toBe(false);
  await click(saveBatchBtn);
  expect(updateSpy).toHaveBeenCalledExactlyOnceWith({ wakeBatchThreshold: 5 });
  expect(store.getState().companionSettings?.wakeBatchThreshold).toBe(5);
  expect(onRefreshAll).toHaveBeenCalledOnce();

  // TaskSubscriptionBell invalidates hebi8-inbox and hebi8-main on toggle.
  const invalidateSpy = vi.spyOn(qc, 'invalidateQueries');
  await render(h(TaskSubscriptionBell, {
    task: { taskId: 'lunar', projectId: 'orbit', humanSubscribed: true, humanUnread: false },
  }));
  await click(get('.sub-bell-btn'));
  expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['hebi8-inbox'] });
  expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['hebi8-main'] });

  // Realtime invalidations cover task.human_notify_updated and bus.state_changed (plus bootstrap on alertResolved).
  const notifyKeys = collectInvalidations([
    { eventId: 'e1', seq: 1, kind: 'task.human_notify_updated', visibility: 'timeline', payload: {} },
  ]);
  expect(notifyKeys).toContainEqual(['hebi8-inbox']);
  expect(notifyKeys).toContainEqual(['hebi8-main']);
  const busAlertKeys = collectInvalidations([
    { eventId: 'e2', seq: 2, kind: 'bus.state_changed', visibility: 'internal', payload: { alertResolved: true } },
  ]);
  expect(busAlertKeys).toContainEqual(['hebi8-inbox']);
  expect(busAlertKeys).toContainEqual(['hebi8-main']);
  expect(busAlertKeys).toContainEqual(['bootstrap']);

  // useRealtimeSync preserves wakeBatchThreshold across settings.companion_changed WS events.
  let socket;
  vi.stubGlobal('WebSocket', class {
    static OPEN = 1;
    readyState = 1;
    constructor() { socket = this; }
    send() {}
    close() {}
  });
  function SyncHarness() {
    useRealtimeSync(0);
    return null;
  }
  await render(h(SyncHarness));
  socket.onopen();
  socket.onmessage({ data: JSON.stringify({ type: 'replay_end', replayHeadSeq: 1 }) });
  socket.onmessage({
    data: JSON.stringify({
      type: 'event',
      event: { seq: 2, kind: 'settings.companion_changed', payload: { displayName: 'OrbitPA', wakeBatchThreshold: 7 } },
    }),
  });
  expect(store.getState().companionSettings).toMatchObject({ displayName: 'OrbitPA', wakeBatchThreshold: 7 });
  socket.onmessage({
    data: JSON.stringify({
      type: 'event',
      event: { seq: 3, kind: 'settings.companion_changed', payload: { displayName: 'Hebi8' } },
    }),
  });
  expect(store.getState().companionSettings).toMatchObject({ displayName: 'Hebi8', wakeBatchThreshold: 7 });

  // Verify live HTTP route envelopes for getHebi8Inbox({ all: true }) and resolveBusAlert.
  const http = vi.fn(async () => new Response('{}'));
  vi.stubGlobal('fetch', http);
  await original.getHebi8Inbox({ all: true });
  expect(http.mock.calls.at(-1)[0]).toBe('/api/hebi8/inbox?all=1');
  await original.resolveBusAlert({ alertKey: 'hop-1' });
  expect(http.mock.calls.at(-1)[0]).toBe('/api/v1/bus/alerts/resolve');
  expect(http.mock.calls.at(-1)[1].method).toBe('POST');
  expect(JSON.parse(http.mock.calls.at(-1)[1].body)).toEqual({ alertKey: 'hop-1' });
  http.mockClear();
  vi.stubGlobal('fetch', vi.fn(() => { throw new Error('Unexpected request outside the preview'); }));
});

test('Turn preserves streaming Detail on mid-turn input, renders multi-epoch formal replies in order, and keeps silent wakeups folded', async () => {
  const mkEv = (attemptId, seq, kind, payload, createdAt = seq * 1000) => ({
    seq,
    eventId: `${attemptId}-e${seq}`,
    streamId: attemptId,
    taskId: 'tsk-epoch-dom',
    attemptId,
    projectId: 'orbit',
    actorKind: 'agent',
    actorId: 'agy',
    kind,
    visibility: 'raw_acp',
    payload,
    createdAt,
  });

  const makeTimeline = (attempt, rawEvents, inTurnInputs = [], replyEventIds = {}) => ({
    snapshotSeq: 50,
    task: {
      taskId: 'tsk-epoch-dom',
      projectId: 'orbit',
      title: 'Multi-epoch streaming test',
      goal: 'Inspect runtime metrics',
      state: attempt.state === 'running' ? 'running' : 'done',
      activeAttemptId: attempt.state === 'running' ? attempt.attemptId : undefined,
      deliveryCount: 0,
      attemptCount: 1,
      openApprovalCount: 0,
      version: 1,
      readyVersion: 1,
      seenReadyVersion: 1,
      createdAt: 1000,
      updatedAt: 9000,
    },
    attempts: [attempt],
    events: [],
    deliveries: [],
    approvals: [],
    annotations: [],
    pendingInputs: [],
    inTurnInputs,
    recentAttemptRaw: { [attempt.attemptId]: rawEvents },
    attemptRawComplete: { [attempt.attemptId]: attempt.state !== 'running' },
    replyEventIds,
    runtimeConfig: {},
  });

  // 1. Live streaming Detail stays open (never collapsing into .proc-details) when 1 or 2 mid-turn human inputs are appended.
  const liveAttempt = {
    attemptId: 'att-live-stream',
    taskId: 'tsk-epoch-dom',
    projectId: 'orbit',
    attemptNo: 1,
    triggerKind: 'initial',
    initiatorActorKind: 'human',
    state: 'running',
    promptText: 'Summarize latency trends',
    startedAt: 1000,
  };
  const liveRaw = [
    mkEv('att-live-stream', 1, 'acp.message_batch', { messageId: 'pre', text: 'Reading metrics file...' }),
    mkEv('att-live-stream', 2, 'acp.tool_call', { toolCallId: 'tc-live-1', name: 'read', title: 'metrics.log', status: 'completed' }),
    mkEv('att-live-stream', 3, 'acp.message_batch', {
      messageId: 'live-detail',
      text: '## Live Latency Summary\n\nP50 is 12ms and P99 is 41ms across the last window.',
    }),
  ];
  vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => ({
    events: qc.getQueryData(['attempt-raw', aid]) ?? [],
    nextCursor: 99,
    hasMore: false,
  }));
  qc.setQueryData(['attempt-raw', 'att-live-stream'], liveRaw);

  const inp1 = { seq: 4, inputId: 'inp-live-1', attemptId: 'att-live-stream', createdAt: 4000, body: 'Also check cold start' };
  const inp2 = { seq: 5, inputId: 'inp-live-2', attemptId: 'att-live-stream', createdAt: 5000, body: 'And note peak memory' };

  for (const inputs of [[], [inp1], [inp1, inp2]]) {
    const tl = makeTimeline(liveAttempt, liveRaw, inputs);
    await render(h(Turn, { key: liveAttempt.attemptId, attempt: liveAttempt, index: 0, isLast: true, tl, displayOnly: true }));
    const cards = all('.turn-detail-card[data-detail-surface="true"]');
    expect(cards).toHaveLength(1);
    expect(cards[0].textContent).toContain('Live Latency Summary');
    expect(cards[0].textContent).toContain('P50 is 12ms');
    const procGroups = all('.proc-details');
    expect(procGroups).toHaveLength(1);
    expect(procGroups[0].textContent).not.toContain('Live Latency Summary');
    const injected = all('.it.u.u-injected');
    expect(injected).toHaveLength(inputs.length);
    for (const bubble of injected) {
      expect(cards[0].compareDocumentPosition(bubble) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    }
  }

  // 2a. Completed multi-epoch turn with two native Detail replies: pre-tool transition folds, both Details + input render in order.
  const dualAttempt = {
    attemptId: 'att-dual-detail',
    taskId: 'tsk-epoch-dom',
    projectId: 'orbit',
    attemptNo: 1,
    triggerKind: 'initial',
    initiatorActorKind: 'human',
    state: 'succeeded',
    promptText: 'Audit primary and fallback paths',
    startedAt: 1000,
    finishedAt: 9000,
  };
  const dualRaw = [
    mkEv('att-dual-detail', 1, 'acp.message_batch', { messageId: 'pre-0', text: 'Inspecting primary path first.' }),
    mkEv('att-dual-detail', 2, 'acp.tool_call', { toolCallId: 'tc-d0', name: 'read', title: 'primary.ts', status: 'completed' }),
    mkEv('att-dual-detail', 3, 'acp.message_batch', { messageId: 'det-0', text: '## Primary Path Report\n\nPrimary handler passes all checks.' }),
    mkEv('att-dual-detail', 6, 'acp.tool_call', { toolCallId: 'tc-d1', name: 'read', title: 'fallback.ts', status: 'completed' }),
    mkEv('att-dual-detail', 7, 'acp.message_batch', { messageId: 'det-1', text: '## Fallback Path Report\n\nFallback handler passes all checks.' }),
  ];
  const dualInput = { seq: 5, inputId: 'inp-dual-1', attemptId: 'att-dual-detail', createdAt: 5000, body: 'Now audit fallback.ts too' };
  qc.setQueryData(['attempt-raw', 'att-dual-detail'], dualRaw);
  const dualTl = makeTimeline(dualAttempt, dualRaw, [dualInput], { 'att-dual-detail': 'att-dual-detail-e7' });
  await render(h(Turn, { key: dualAttempt.attemptId, attempt: dualAttempt, index: 0, isLast: true, tl: dualTl, displayOnly: true }));

  const dualCards = all('.turn-detail-card[data-detail-surface="true"]');
  const dualInjected = get('.it.u.u-injected');
  expect(dualCards).toHaveLength(2);
  expect(dualCards[0].textContent).toContain('Primary Path Report');
  expect(dualCards[1].textContent).toContain('Fallback Path Report');
  expect(dualInjected?.textContent).toContain('Now audit fallback.ts too');
  expect(dualCards[0].compareDocumentPosition(dualInjected) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(dualInjected.compareDocumentPosition(dualCards[1]) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  // Pre-tool transition prose is folded inside the collapsed process group until expanded.
  expect(host.textContent).not.toContain('Inspecting primary path first.');
  await click(get('.proc-details .proc-summary'));
  expect(host.textContent).toContain('Inspecting primary path first.');

  // 2b. Completed multi-epoch turn ending with bus_say(end=true) + Done.: Epoch 0 Detail, human input, and Epoch 1 Say stay visible while Done. folds.
  const sayEndAttempt = {
    attemptId: 'att-detail-then-say',
    taskId: 'tsk-epoch-dom',
    projectId: 'orbit',
    attemptNo: 1,
    triggerKind: 'initial',
    initiatorActorKind: 'human',
    state: 'succeeded',
    promptText: 'Check stage 1 then stage 2',
    startedAt: 1000,
    finishedAt: 9000,
  };
  const sayEndRaw = [
    mkEv('att-detail-then-say', 1, 'acp.message_batch', { messageId: 'pre-s0', text: 'Opening stage 1 logs...' }),
    mkEv('att-detail-then-say', 2, 'acp.tool_call', { toolCallId: 'tc-s0', name: 'read', title: 'stage1.log', status: 'completed' }),
    mkEv('att-detail-then-say', 3, 'acp.message_batch', { messageId: 'det-s0', text: '## Stage 1 Findings\n\nAll stage 1 checks passed.' }),
    mkEv('att-detail-then-say', 6, 'acp.tool_call', { toolCallId: 'tc-s1', name: 'read', title: 'stage2.log', status: 'completed' }),
    mkEv('att-detail-then-say', 7, 'acp.message_batch', { source: 'bus_say', phase: 'final_answer', text: 'Stage 2 checks passed too.' }),
    mkEv('att-detail-then-say', 8, 'acp.message_batch', { messageId: 'done-s1', text: 'Done.' }),
  ];
  const sayEndInput = { seq: 5, inputId: 'inp-say-1', attemptId: 'att-detail-then-say', createdAt: 5000, body: 'Also confirm stage 2' };
  qc.setQueryData(['attempt-raw', 'att-detail-then-say'], sayEndRaw);
  const sayEndTl = makeTimeline(sayEndAttempt, sayEndRaw, [sayEndInput], { 'att-detail-then-say': 'att-detail-then-say-e7' });
  await render(h(Turn, { key: sayEndAttempt.attemptId, attempt: sayEndAttempt, index: 0, isLast: true, tl: sayEndTl, displayOnly: true }));

  const stage1Card = get('.turn-detail-card[data-detail-surface="true"]');
  const stage2Input = get('.it.u.u-injected');
  const stage2Say = get('.say-msg.bus-reply-seg .say-msg-body');
  expect(stage1Card?.textContent).toContain('Stage 1 Findings');
  expect(stage2Input?.textContent).toContain('Also confirm stage 2');
  expect(stage2Say?.textContent).toContain('Stage 2 checks passed too.');
  expect(stage1Card.compareDocumentPosition(stage2Input) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(stage2Input.compareDocumentPosition(stage2Say) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(host.textContent).not.toContain('Opening stage 1 logs...');
  expect(host.textContent).not.toContain('Done.');

  // 3. Silent subscribed background wakeup with Done. keeps close token folded inside .proc-details,
  //    while a subscribed wakeup with substantive Markdown prose expands into .turn-detail-card.
  const silentAttempt = {
    attemptId: 'att-silent-wake',
    taskId: 'tsk-epoch-dom',
    projectId: 'orbit',
    attemptNo: 1,
    triggerKind: 'bus_wakeup',
    initiatorActorKind: 'system',
    busWakeReason: 'feed_alert',
    turnPresenceMode: 'subscribed_wakeup',
    state: 'succeeded',
    promptText: '[Bus Wakeup · feed_alert]\n\nSubscribed feed alerts:\n- [ci] green heartbeat',
    startedAt: 1000,
    finishedAt: 3000,
  };
  const silentRaw = [
    mkEv('att-silent-wake', 1, 'acp.thought_batch', { text: 'Heartbeat is healthy, no alert needed.' }),
    mkEv('att-silent-wake', 2, 'acp.message_batch', { text: 'Done.' }),
  ];
  qc.setQueryData(['attempt-raw', 'att-silent-wake'], silentRaw);
  const silentTl = makeTimeline(silentAttempt, silentRaw, []);
  await render(h(Turn, { key: silentAttempt.attemptId, attempt: silentAttempt, index: 0, isLast: true, tl: silentTl, displayOnly: true }));

  expect(all('.turn-detail-card[data-detail-surface="true"]')).toHaveLength(0);
  expect(all('.say-msg')).toHaveLength(0);
  expect(get('.proc-details')).not.toBeNull();
  expect(host.textContent).not.toContain('Done.');

  const proseWakeAttempt = {
    ...silentAttempt,
    attemptId: 'att-prose-wake',
    replyKind: 'prose',
  };
  const proseWakeRaw = [
    mkEv('att-prose-wake', 1, 'acp.thought_batch', { text: 'Compiling full report.' }),
    mkEv('att-prose-wake', 2, 'acp.message_batch', { text: '## Audit Report\n\nAll 4 defects isolated.' }),
  ];
  qc.setQueryData(['attempt-raw', 'att-prose-wake'], proseWakeRaw);
  const proseWakeTl = makeTimeline(proseWakeAttempt, proseWakeRaw, [], { 'att-prose-wake': 'att-prose-wake-e2' });
  await render(h(Turn, { key: proseWakeAttempt.attemptId, attempt: proseWakeAttempt, index: 0, isLast: true, tl: proseWakeTl, displayOnly: true }));

  expect(all('.turn-detail-card[data-detail-surface="true"]')).toHaveLength(1);
  expect(get('.turn-detail-card[data-detail-surface="true"]')?.textContent).toContain('All 4 defects isolated.');
});
