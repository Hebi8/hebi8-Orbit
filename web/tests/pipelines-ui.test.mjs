// @vitest-environment happy-dom
import { act, createElement as h, Fragment } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { api, ApiError } from '../src/lib/api';
import { defaultCurfew } from '../src/lib/orbit';
import { useCurfew } from '../src/hooks/useCurfew';
import { useRealtimeSync, collectInvalidations } from '../src/hooks/useRealtimeSync';
import { BUS_KEY, busScope, refreshBus } from '../src/hooks/queries';
import { Sidebar } from '../src/components/Sidebar';
import { MobileTabs } from '../src/components/MobileTabs';
import { CommandPalette } from '../src/components/CommandPalette';
import { HomePage } from '../src/pages/HomePage';
import { PipelinesPage } from '../src/pages/PipelinesPage';
import { countdown } from '../src/pages/pipelines/Runs';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';
import { createPreviewApi } from '../src/preview/api';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;
const live = { ...api };
let root, host, qc, mock, boot, hidden, network;
const get = (sel, inEl = host) => inEl.querySelector(sel);
const all = (sel, inEl = host) => [...inEl.querySelectorAll(sel)];
const tick = (ms = 5) => act(async () => vi.advanceTimersByTimeAsync(ms));
const label = (name, inEl) => get(`[aria-label="${name}"]`, inEl);
const button = (text, inEl = host) => all('button', inEl).find((b) => b.textContent.trim() === text);
const row = (name, el = host) => label(name, el).closest('.pipe-item');
const click = async (el) => { expect(el).toBeTruthy(); await act(async () => el.click()); await tick(); };
const key = (el, key, props = {}) => act(async () => {
  el.dispatchEvent(new KeyboardEvent('keydown', { bubbles: true, cancelable: true, key, ...props }));
});
const type = (el, text) => act(async () => {
  Object.getOwnPropertyDescriptor(Object.getPrototypeOf(el), 'value').set.call(el, text);
  el.dispatchEvent(new Event('input', { bubbles: true }));
});
const choose = async (name, value, el) => {
  await click(label(name, el));
  await click(all('[role="menuitemradio"]').find((item) => item.textContent.includes(value)));
};
const render = async (view) => {
  await act(async () => root.render(h(QueryClientProvider, { client: qc }, view)));
  await tick();
};
const page = (view = 'listeners', workspace = boot) => render(h(PipelinesPage, { boot: workspace, view }));
const status = (state) => act(async () => { store.setState(state); });
const visibility = async (value) => {
  hidden.mockReturnValue(!value);
  await act(async () => document.dispatchEvent(new Event('visibilitychange')));
  await tick();
};
const refresh = async () => { await act(async () => { await refreshBus(qc); }); await tick(); };
const form = () => get('form');
const submit = () => click(get('[type=submit]', form()));

beforeEach(async () => {
  vi.useFakeTimers();
  hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(false);
  vi.spyOn(navigator, 'onLine', 'get').mockReturnValue(true);
  network = vi.fn(async () => { throw new Error('unexpected network'); });
  vi.stubGlobal('fetch', network);
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  store.setState({ curfewCutoff: defaultCurfew, curfewActive: false, previewPhase: null, wsStatus: 'live',
    hubLatency: 12, hubMigration: null, sidebarCollapsed: false, toast: null, cmdkOpen: false });
  mock = createPreviewApi();
  Object.assign(api, mock);
  boot = await mock.bootstrap();
  qc.setQueryData(['bootstrap'], boot);
});

afterEach(async () => {
  await act(async () => root.unmount());
  qc.clear();
  host.remove();
  expect(network).not.toHaveBeenCalled();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  Object.assign(api, live);
  delete api.setBusPreset;
  vi.useRealTimers();
});

test('desktop and mobile navigation share the single mark, stay independent of session rows, and work during rest', async () => {
  const route = { name: 'pipelines', view: 'backplane' };
  const nav = (current) => render(h(Fragment, null,
    h(Sidebar, { boot, route: current }), h(HomePage, { boot }), h(MobileTabs, { route: current, hasUrgent: false })));
  const read = vi.spyOn(api, 'getBusBackplane');
  await nav({ name: 'home' });
  expect(all('.quick .qi').map((b) => b.textContent.replace('⌘N', ''))).toEqual(['新建线程', 'Hebi8', '管道']);
  expect(all('.side-scroll-nav .qi').map((b) => b.textContent)).toEqual(['总览', '产物']);
  expect(all('.mtabs button').map((b) => b.textContent)).toEqual(['总览', 'Hebi8', '产物', '新建']);
  expect(get('.home-header .hact').firstElementChild.classList.contains('only-mobile')).toBe(true);
  expect(get('.home-pipelines svg').getAttribute('width')).toBe('17');
  const pipeNavBtn = () => all('.quick .qi').find((b) => b.textContent.includes('管道'));
  expect(pipeNavBtn().querySelector('svg').getAttribute('width')).toBe('15');
  const sessionMarks = () => all('.projects [data-status-mark]').map((item) => item.dataset.statusMark);
  const initial = sessionMarks();
  expect(read).toHaveBeenCalledTimes(1);
  await tick(59_000);
  expect(read).toHaveBeenCalledTimes(1);
  await tick(1000);
  expect(read).toHaveBeenCalledTimes(2);
  for (const [preset, mark] of [['failed', 'failed'], ['hop', 'needs-you'], ['normal', undefined], ['rss', 'failed']]) {
    mock.setBusPreset(preset);
    await refresh();
    const item = pipeNavBtn();
    expect(all('.smark', item)).toHaveLength(1);
    expect(get('.smark', item).dataset.statusMark).toBe(mark);
    expect(get('.home-pipelines .smark')?.dataset.statusMark).toBe(mark);
    expect(sessionMarks()).toEqual(initial);
  }
  await click(get('.home-pipelines'));
  expect(location.hash).toBe('#/pipelines');
  await nav(route);
  expect(get('.quick .qi.on').textContent).toBe('管道');
  expect(get('.mtabs [aria-current]')).toBeNull();
  await click(get('.mtabs button'));
  expect(location.hash).toBe('#/');
  await status({ previewPhase: 'umbra' });
  await render(h(CommandPalette, { boot }));
  for (const [name, hash] of [
    ['管道 · 待处理', '#/pipelines'], ['管道 · 自动化', '#/pipelines?view=listeners'],
    ['管道 · 运行记录', '#/pipelines?view=runs'], ['管道 · 诊断', '#/pipelines?view=backplane'],
  ]) {
    await click(get('.ck-list') && all('.ck-i').find((b) => b.textContent.includes(name)));
    expect(location.hash).toBe(hash);
  }
});

test('Webhook setup uses a password input, prunes spawn fields, copies the Hub address and confirms deletion', async () => {
  const save = vi.spyOn(api, 'upsertBusWebhook');
  const remove = vi.spyOn(api, 'deleteBusWebhook');
  const copy = vi.spyOn(navigator.clipboard, 'writeText').mockResolvedValue();
  const pa = vi.spyOn(api, 'getHebi8Main');
  await page();
  expect(get('select')).toBeNull();
  await click(label('新建外部管道源'));
  await click(button('HMAC Webhook'));
  const password = label('HMAC 密钥');
  expect(password.type).toBe('password');
  await type(label('来源 ID'), '..');
  await submit();
  expect(form().textContent).toContain('来源 ID 仅限');
  await type(label('来源 ID'), 'alpha');
  await submit();
  expect(save).not.toHaveBeenCalled();
  await type(password, 'fixture-only');
  await type(label('事实模板'), 'ci:{{source}}={{status}} {{event}} {{action}} {{fact}}');
  expect(get('output').textContent).toContain('ci:alpha=passed push completed checks=ok');
  await choose('投递模式', '直达会话');
  await choose('唤醒目标', '自动新建项目线程');
  await choose('目标项目', 'hebi8-Orbit');
  await click(label('执行机器'));
  expect(get('[role="menu"]').textContent).not.toContain('deploy-vps');
  await click(button('mac-node', get('[role="menu"]')));
  await choose('Agent', 'Codex');
  await choose('模型', 'gpt-5.5');
  await type(label('标签'), ' ci, ci , build ');
  expect(form().textContent).toContain('每条命中会新建一个顶层线程');
  expect(pa).not.toHaveBeenCalled();
  await submit();
  expect(save.mock.calls[0][0]).toMatchObject({ target_mailbox: 'spawn:orbit', mode: 'immediate',
    meta: { spawn: { machineId: 'mac-node', adapter: 'codex', model: 'gpt-5.5', tags: ['ci', 'build'] } } });
  expect(password.value).toBe('');
  expect(JSON.stringify(qc.getQueriesData({ queryKey: busScope(boot) }))).not.toContain('fixture-only');
  expect(qc.getMutationCache().getAll()).toHaveLength(0);
  await click(label('复制 Webhook 地址'));
  expect(copy).toHaveBeenCalledWith('https://orbit.example.ts.net/api/hooks/alpha');
  const source = () => row('Webhook alpha');
  await click(button('编辑', source()));
  expect(label('来源 ID').readOnly).toBe(true);
  expect(label('HMAC 密钥').value).toBe('');
  await choose('唤醒目标', 'Hebi8 主线');
  expect(pa).toHaveBeenCalledTimes(1);
  await choose('唤醒目标', '既有会话');
  await type(label('搜索会话'), 'cache');
  await tick();
  await choose('既有会话', 'cache');
  await submit();
  const input = JSON.parse(JSON.stringify(save.mock.calls[1][0]));
  expect(input.target_mailbox).toBe('task:cache');
  expect(input).not.toHaveProperty('meta');
  expect(input).not.toHaveProperty('topic_id');
  expect(input).not.toHaveProperty('secret_hmac');
  await click(get('[role=switch]', source()));
  expect(save.mock.calls[2][0]).toMatchObject({ enabled: false, target_mailbox: 'task:cache' });
  expect(save.mock.calls[2][0]).not.toHaveProperty('secret_hmac');
  await click(button('删除', source()));
  await key(document, 'Escape');
  expect(button('确认删除', source())).toBeUndefined();
  await click(button('删除', source()));
  await click(get('.pipe-toolbar'));
  expect(button('确认删除', source())).toBeUndefined();
  await click(button('删除', source()));
  await page('backplane');
  await page();
  expect(button('确认删除', source())).toBeUndefined();
  expect(remove).not.toHaveBeenCalled();
  await click(button('删除', source()));
  await click(button('确认删除', source()));
  expect(remove).toHaveBeenCalledTimes(1);
  expect(label('Webhook alpha')).toBeNull();
});

test('RSS saves return the actual topic. Poll results, silent topics, read-only topics and retained subscriptions are distinct', async () => {
  const save = vi.spyOn(api, 'upsertBusRSS');
  const subscribe = vi.spyOn(api, 'subscribeBusTopic');
  const remove = vi.spyOn(api, 'deleteBusRSS');
  await page();
  await click(label('启用 Orbit 发布记录'));
  expect(save.mock.calls[0][0]).toEqual({ source_id: 'releases', title: 'Orbit 发布记录',
    feed_url: 'https://example.com/releases.atom', poll_interval_sec: 600, enabled: false });
  await click(label('RSS Orbit 发布记录'));
  for (const message of ['新增 1 条', '304', '新增 0 条']) {
    await click(button('立即抓取'));
    expect(row('RSS Orbit 发布记录').textContent).toContain(message);
  }
  await click(label('RSS 潮汐观测站'));
  await click(button('立即抓取'));
  expect(row('RSS 潮汐观测站').textContent).toContain('抓取失败');
  await click(label('新建外部管道源'));
  await click(button('RSS/Atom'));
  expect(label('抓取间隔').value).toBe('900');
  await type(label('订阅源地址'), 'file:///etc');
  await submit();
  expect(save).toHaveBeenCalledTimes(1);
  await type(label('订阅源地址'), 'https://example.org/stories.atom');
  await type(label('来源标题'), 'Stories');
  await type(label('抓取间隔'), '59');
  await submit();
  expect(save).toHaveBeenCalledTimes(1);
  await type(label('抓取间隔'), '60');
  await submit();
  const source = () => row('RSS Stories');
  expect(source().textContent).toContain('尚未抓取');
  const topic = get('.pipe-topic', source()).getAttribute('aria-label').split(' ')[1];
  await click(button('新增订阅', source()));
  await choose('唤醒目标', '自动新建项目线程');
  await choose('目标项目', 'hebi8-Orbit');
  expect(label('执行机器')).toBeNull();
  await choose('唤醒模式', '符合条件时唤醒');
  await submit();
  expect(subscribe).not.toHaveBeenCalled();
  await type(label('过滤条件'), 'release');
  await submit();
  expect(subscribe).toHaveBeenCalledWith({ mailbox_id: 'spawn:orbit', topic_id: topic, wake_mode: 'match', wake_filter: 'release' });
  await click(button('修改', source()));
  await choose('唤醒模式', '每条都唤醒');
  await submit();
  expect(subscribe.mock.calls[1][0].wake_filter).toBe('');
  await click(button('删除', source()));
  expect(source().textContent).toContain('停止抓取并移除来源，保留主题历史和订阅');
  expect(remove).not.toHaveBeenCalled();
  await click(button('确认删除', source()));
  expect(label('RSS Stories')).toBeNull();
  await click(label('全部主题订阅'));
  for (const topic of ['hebi8:inbox', 'workspace:presence']) {
    expect(get('button', label('主题订阅 ' + topic))).toBeNull();
  }
  expect(label('主题订阅 webhook:build').textContent).toContain('订阅不会唤醒会话');
  await click(button('退订', label('主题订阅 ' + topic)));
  await click(button('确认退订', label('主题订阅 ' + topic)));
  expect(label('主题订阅 ' + topic)).toBeNull();
});

test('schedules copy instead of editing old rules, send one time field, use cached Hebi8 and confirm cancellation', async () => {
  const create = vi.spyOn(api, 'createBusSchedule');
  const cancel = vi.spyOn(api, 'cancelBusSchedule');
  const main = vi.spyOn(api, 'getHebi8Main');
  qc.setQueryData(['hebi8-main'], await mock.getHebi8Main());
  await page();
  await click(label('新建调度'));
  await type(label('调度标题'), 'Check now');
  expect(form().textContent).toContain('立即到期');
  await choose('唤醒目标', 'Hebi8 主线');
  expect(main).not.toHaveBeenCalled();
  await submit();
  const first = create.mock.calls[0][0];
  expect(first).toMatchObject({ title: 'Check now', body: 'Check now', target_id: 'task:hebi8', target_kind: 'direct',
    rule_kind: 'once', delay_sec: 0, priority: 'normal', max_runs: 1 });
  expect(first).not.toHaveProperty('run_at');
  await click(button('取消', row('Check now')));
  expect(cancel).not.toHaveBeenCalled();
  await click(button('确认取消', row('Check now')));
  expect(cancel).toHaveBeenCalledTimes(1);
  expect(label('Check now')).toBeNull();
  await choose('调度状态', '已完成与已取消');
  expect(label('Check now')).not.toBeNull();
  expect(button('取消', row('Check now'))).toBeUndefined();
  await click(label('Check now'));
  await click(button('复制为新草稿', row('Check now')));
  expect(label('调度标题').value).toBe('Check now');
  await type(label('调度标题'), 'Send topic');
  await choose('唤醒目标', '发布到主题');
  await type(label('主题 ID'), 'daily:brief');
  await choose('调度规则', '固定间隔');
  await type(label('间隔秒数'), '2');
  await submit();
  expect(create.mock.calls[1][0]).toMatchObject({ rule_kind: 'interval', interval_sec: 2, target_kind: 'topic', target_id: 'daily:brief' });
  for (const k of ['schedule_id', 'delay_sec', 'run_at', 'meta']) expect(create.mock.calls[1][0]).not.toHaveProperty(k);
  await click(label('Send topic'));
  expect(row('Send topic').textContent).toContain('主题订阅 · daily:brief');
});

test('facts trim, deduplicate and guard IME confirmation. A competing trigger does not report a cancellation', async () => {
  const create = vi.spyOn(api, 'createBusGate');
  const cancel = vi.spyOn(api, 'deleteBusGate');
  await page();
  await click(label('新建唤醒规则'));
  const input = label('自定义事实');
  await type(input, ' ci:ready ');
  await key(input, 'Enter', { isComposing: true });
  expect(label('移除 ci:ready')).toBeNull();
  await key(input, 'Enter');
  await type(input, 'ci:ready');
  await click(button('添加条件'));
  expect(all('.pipe-chip')).toHaveLength(1);
  await choose('条件预设', '执行成功');
  await choose('执行会话', 'cache');
  await click(button('添加条件'));
  await choose('条件预设', '审查通过');
  await choose('被审查会话', 'cache');
  await click(button('添加条件'));
  await click(button('专注', form()));
  await choose('优先级', '紧急');
  await choose('唤醒目标', 'Hebi8 主线');
  await type(label('唤醒提示'), ' next ');
  await submit();
  expect(create.mock.calls[0][0]).toEqual({
    title: '', target_mailbox: 'task:hebi8', wake_prompt: 'next', meta: { priority: 'urgent' },
    required_facts: ['ci:ready', 'task:cache=succeeded', 'review:cache=approved'], not_during_presence: ['focus'],
  });
  const created = row('next');
  await click(button('取消唤醒规则', created));
  expect(cancel).not.toHaveBeenCalled();
  cancel.mockResolvedValueOnce({ state: 'triggered' });
  await click(button('确认取消', created));
  expect(store.getState().toast.text).toContain('已触发');
  await click(button('取消唤醒规则', created));
  await click(button('确认取消', created));
  expect(store.getState().toast.text).toBe('唤醒规则已取消');
});

test('Signal previews all matching gates, locks by fact and releases only an eligible gate until Presence changes', async () => {
  const signal = vi.spyOn(api, 'signalBusGate');
  const set = vi.spyOn(api, 'updateBusPresence');
  await page();
  await click(label('门 A · 缓存验收'));
  await click(button('查看条件进度 →'));
  expect(location.hash).toBe('#/pipelines?view=runs');
  await page('runs');
  const a = get('#pipe-gate-gate-a'), b = get('#pipe-gate-gate-b');
  expect(get('.pipe-disclosure', a).getAttribute('aria-expanded')).toBe('true');
  expect(a.textContent).toContain('task:cache=succeeded · 已满足');
  expect(a.textContent).toContain('影响 2 条规则');
  expect(a.textContent).toContain('门 B · 发布检查 → task:serial');
  expect(all('.pipe-signal', a)).toHaveLength(1);
  await click(get('.pipe-disclosure', b));
  const evidence = label('手动满足证据', a);
  await type(evidence, '🌙'.repeat(501));
  await click(button('手动满足条件', a));
  expect(signal).not.toHaveBeenCalled();
  await type(evidence, 'verified');
  await type(label('筛选当前视角'), 'missing');
  expect(get('#pipe-armed').hidden).toBe(true);
  await type(label('筛选当前视角'), '');
  expect(label('手动满足证据', get('#pipe-gate-gate-a')).value).toBe('verified');
  let fulfill;
  signal.mockImplementationOnce((input) => new Promise((resolve) => { fulfill = () => resolve(mock.signalBusGate(input)); }));
  await click(button('手动满足条件', a));
  expect(button('手动满足条件', b).disabled).toBe(true);
  await click(button('手动满足条件', b));
  expect(signal).toHaveBeenCalledExactlyOnceWith({ fact: 'review:cache=approved', evidence: 'verified' });
  await act(async () => fulfill());
  await tick();
  expect(a.textContent).toContain('2/2 · 已触发');
  expect(b.textContent).toContain('全部条件已满足 · 等待离开休眠状态后放行');
  expect(store.getState().toast.text).toContain('已更新 2 条规则 · 触发 1 条');
  await click(label('工作区状态 · 休眠'));
  await choose('选择工作区状态', '在线');
  expect(form().textContent).toContain('可能立即放行 1 条');
  await type(label('状态备注'), '🌙'.repeat(401));
  await submit();
  expect(set).not.toHaveBeenCalled();
  await type(label('状态备注'), '');
  await submit();
  expect(set).toHaveBeenCalledExactlyOnceWith({ status: 'online', note: '' });
  expect(b.textContent).toContain('1/1 · 已触发');
  expect((await mock.getBusBackplane()).counts.armed).toBe(0);
  await page();
  expect(row('门 B · 发布检查').textContent).toContain('1/1 · 已触发');
});

test('backplane projects directions and spool facts, pages direct messages without consuming, and filters feed without raw payload', async () => {
  const peek = vi.spyOn(api, 'peekBusMessages');
  const before = await mock.getBusBackplane();
  await page('backplane');
  const back = get('#panel-backplane');
  expect(peek).not.toHaveBeenCalled();
  expect(get('.pipe-spool[href="#/settings?machine=aux-node"]').textContent).toContain('审批结果未知，需核对');
  expect(get('.pipe-spool[href="#/settings?machine=hub-node"]').textContent).toContain('Outbox 0');
  expect(get('.pipe-spool[href="#/settings?machine=worker-node"]').textContent).toContain('未上报');
  expect(get('.pipe-spool[href="#/settings?machine=deploy-vps"]')).toBeNull();
  expect(get('.pipe-ticket [href="#/t/lunar"]')).not.toBeNull();
  expect(get('.pipe-ticket [href="#/p/orbit"]')).not.toBeNull();
  expect(back.textContent).toContain('跳数 5');
  await page('runs');
  const runs = get('#panel-runs');
  expect(runs.textContent).toContain('1/3 · 等待其他会话');
  expect(runs.textContent).toContain('1/2 · 已提前回传');
  for (const kind of ['审查中', '修订中', '需要介入', '任务委派', '按顺序执行', '向主线回传', '↔']) {
    expect(runs.textContent).toContain(kind);
  }
  await page('backplane');
  expect(all('.pipe-feed').map((r) => r.textContent.match(/#(\d+)/)[1])).toEqual(['79', '68', '64', '49']);
  await type(label('筛选入站样本'), 'tide:station');
  expect(all('.pipe-feed')).toHaveLength(1);
  await click(label('个人 ADE 视觉与无感漫游', back));
  await click(button('查看未读直达 · 23'));
  expect(all('.pipe-peek article')).toHaveLength(20);
  expect(get('.pipe-peek').textContent).toContain('静默广播');
  await click(button('下一页'));
  expect(peek.mock.calls[1][0]).toEqual({ mailboxId: 'task:lunar', afterSeq: 77, limit: 20 });
  expect(all('.pipe-peek article')).toHaveLength(23);
  expect(button('下一页')).toBeUndefined();
  await page('runs');
  expect(get('#pipe-settled').textContent).toContain('已投递或跳过 · 50');
  await click(button('查看全部 50 条'));
  expect(all('#pipe-settled .pipe-ticket')).toHaveLength(50);
  await page('backplane');
  expect(all('.pipe-peek article')).toHaveLength(23);
  const after = await mock.getBusBackplane();
  for (const key of ['mailboxes', 'subscriptions', 'counts', 'wakeTickets']) expect(after[key]).toEqual(before[key]);
  expect(all('.pipe-ticket button').every((b) => b.hasAttribute('aria-expanded'))).toBe(true);
});

test('only the active view polls, with one refresh per history switch and no polling for countdown ticks', async () => {
  const read = vi.spyOn(api, 'getBusBackplane');
  const hooks = vi.spyOn(api, 'listBusWebhooks');
  const presence = vi.spyOn(api, 'getBusPresence');
  const view = (face) => render(h(Fragment, null,
    h(Sidebar, { boot, route: { name: 'pipelines', view: face } }), h(PipelinesPage, { boot, view: face })));
  expect(countdown(-10)).toBe('00:00');
  expect(countdown(3661000)).toBe('1:01:01');
  await view('listeners');
  expect(read).toHaveBeenCalledTimes(1);
  await click(label('新建调度'));
  await type(label('调度标题'), 'Keep across polls');
  await tick(30_000);
  expect(hooks).toHaveBeenCalledTimes(2);
  expect(presence).toHaveBeenCalledTimes(2);
  expect(read).toHaveBeenCalledTimes(1);
  await tick(30_000);
  expect(read).toHaveBeenCalledTimes(2);
  await view('runs');
  expect(read).toHaveBeenCalledTimes(3);
  const countdownText = () => get('.pipe-timer').textContent;
  const before = countdownText();
  await tick(1100);
  expect(countdownText()).not.toBe(before);
  expect(read).toHaveBeenCalledTimes(3);
  await tick(3900);
  expect(read).toHaveBeenCalledTimes(4);
  await visibility(false);
  const frozen = countdownText();
  await tick(65_000);
  await refresh();
  expect(countdownText()).toBe(frozen);
  expect(read).toHaveBeenCalledTimes(4);
  expect(hooks).toHaveBeenCalledTimes(3);
  await visibility(true);
  expect(read).toHaveBeenCalledTimes(5);
  await view('listeners');
  expect(label('调度标题').value).toBe('Keep across polls');
  expect(read).toHaveBeenCalledTimes(6);
  await tick(5000);
  expect(read).toHaveBeenCalledTimes(6);
  expect(read.mock.calls.every(([opts]) => opts.feedLimit === 30 && opts.ticketLimit === 50)).toBe(true);
  expect(read.mock.calls.map(([opts]) => opts.includeSettled)).toEqual([false, false, true, true, true, false]);
});

test('250ms WS coalescing covers task.blocked, bus, approval, delivery, replay and handover without hidden refreshes', async () => {
  const read = vi.spyOn(api, 'getBusBackplane');
  let socket;
  class Socket {
    static OPEN = 1;
    readyState = 1;
    constructor() { socket = this; }
    send() {}
    close() {}
    frame(msg) { this.onmessage({ data: JSON.stringify(msg) }); }
  }
  vi.stubGlobal('WebSocket', Socket);
  function Live() {
    useRealtimeSync(1);
    return h(PipelinesPage, { boot, view: 'backplane' });
  }
  await render(h(Live));
  let seq = 1;
  const frame = (kind) => socket.frame({ type: 'event', event: { seq: ++seq, kind } });
  await act(async () => {
    socket.onopen();
    socket.frame({ type: 'replay_end' });
    for (const kind of ['task.blocked', 'bus.alert', 'approval.requested', 'delivery.created', 'attempt.started']) {
      expect(collectInvalidations([{ kind }])).toContainEqual([BUS_KEY]);
      frame(kind);
    }
  });
  await tick(249);
  expect(read).toHaveBeenCalledTimes(1);
  await tick(1);
  expect(read).toHaveBeenCalledTimes(2);
  await visibility(false);
  await act(async () => {
    frame('task.updated');
    frame('bus.signal');
    socket.onclose();
  });
  await tick(1100);
  await act(async () => { socket.onopen(); socket.frame({ type: 'replay_end' }); });
  await tick(300);
  expect(read).toHaveBeenCalledTimes(2);
  await visibility(true);
  expect(read).toHaveBeenCalledTimes(3);
  await act(async () => socket.onclose());
  await tick(1100);
  await act(async () => {
    socket.onopen();
    socket.frame({ type: 'replay', events: [{ kind: 'task.blocked', seq: ++seq }] });
    socket.frame({ type: 'replay_end' });
    socket.frame({ type: 'hub.migrated', newHubUrl: 'https://orbit.example.ts.net', targetMachineId: 'aux-node', handoverId: 'change' });
  });
  await tick(300);
  expect(read).toHaveBeenCalledTimes(5);
  await act(async () => socket.frame({ type: 'hub.migrated', newHubUrl: 'https://orbit.example.ts.net', targetMachineId: 'mac-node', handoverId: 'return' }));
  await tick(250);
  expect(read).toHaveBeenCalledTimes(6);
});

test('offline query failures retain the last successful sample and drafts, rejects writes without later replay', async () => {
  const save = vi.spyOn(api, 'createBusSchedule');
  await page();
  await click(label('新建调度'));
  await type(label('调度标题'), 'Draft');
  await choose('唤醒目标', 'Hebi8 主线');
  await status({ previewPhase: 'coasting' });
  await refresh();
  expect(label('Webhook build')).not.toBeNull();
  expect(get('.pipe-toolbar').textContent).toContain('上次更新');
  expect(get('button[type=submit]').disabled).toBe(true);
  await act(async () => form().dispatchEvent(new Event('submit', { bubbles: true, cancelable: true })));
  await page('backplane');
  expect(get('#pipe-failed').textContent).toContain('投递失败');
  await page();
  expect(label('调度标题').value).toBe('Draft');
  await status({ previewPhase: 'in-orbit' });
  await refresh();
  expect(save).not.toHaveBeenCalled();
  expect(qc.getMutationCache().getAll()).toHaveLength(0);
  save.mockRejectedValueOnce(new ApiError(503, 'ERR_BUS_UNAVAILABLE', '服务暂不可用'));
  await submit();
  expect(save).toHaveBeenCalledTimes(1);
  expect(label('调度标题').value).toBe('Draft');
  expect(form().textContent).toContain('服务暂不可用');
  await tick(30_000);
  expect(save).toHaveBeenCalledTimes(1);
});

test('cross-midnight cutoff locks direct writes, retains drafts and face filters and never submits on wake', async () => {
  vi.setSystemTime(new Date(2026, 11, 16, 23, 29, 59));
  store.setState({ curfewCutoff: { ...defaultCurfew, enabled: true } });
  const create = vi.spyOn(api, 'createBusSchedule');
  const signal = vi.spyOn(api, 'signalBusGate');
  function Clock({ view }) {
    useCurfew();
    return h(PipelinesPage, { boot, view });
  }
  await render(h(Clock, { view: 'listeners' }));
  await type(label('筛选当前视角'), 'build');
  await click(label('新建调度'));
  await type(label('调度标题'), 'Draft');
  await choose('唤醒目标', 'Hebi8 主线');
  await tick(1000);
  expect(get('button[type=submit]').disabled).toBe(true);
  expect(label('工作区状态 · 休眠').disabled).toBe(true);
  expect(all('[role=switch]').every((b) => b.disabled)).toBe(true);
  await key(label('调度标题'), 'Enter');
  await act(async () => form().dispatchEvent(new Event('submit', { bubbles: true, cancelable: true })));
  await expect(mock.updateMachine('mac-node', { allowedRoots: [] })).rejects.toMatchObject({ code: 'CURFEW_ACTIVE' });
  await render(h(Clock, { view: 'runs' }));
  expect(label('筛选当前视角').value).toBe('');
  await click(label('门 A · 缓存验收', get('#panel-runs')));
  expect(button('手动满足条件').disabled).toBe(true);
  await click(button('手动满足条件'));
  expect(signal).not.toHaveBeenCalled();
  await render(h(Clock, { view: 'backplane' }));
  await click(label('个人 ADE 视觉与无感漫游', get('#panel-backplane')));
  await click(button('查看未读直达 · 23'));
  expect(get('.pipe-peek')).not.toBeNull();
  await render(h(Clock, { view: 'listeners' }));
  vi.setSystemTime(new Date(2026, 11, 17, 7, 30));
  await act(async () => window.dispatchEvent(new Event('pageshow')));
  expect(label('筛选当前视角').value).toBe('build');
  expect(label('调度标题').value).toBe('Draft');
  expect(get('button[type=submit]').disabled).toBe(false);
  expect(create).not.toHaveBeenCalled();
});

test.each([['disabled', '未启用'], ['unhealthy', '暂不可达'], ['fenced', '围栏只读']])(
  'bus preset %s retains Hub projections and prevents writes', async (preset, text) => {
    mock.setBusPreset(preset);
    await page('backplane');
    expect(get('.pipe-toolbar').textContent).toContain(text);
    expect(get('#pipe-armed').textContent).toContain('门 A');
    expect(get('#pipe-armed').textContent).toContain('交叉审查');
    expect(button('取消唤醒规则', get('#pipe-armed')).disabled).toBe(true);
    if (preset !== 'fenced') expect(get('#pipe-pending')).toBeNull();
    await page();
    expect(label('新建调度').disabled).toBe(true);
    expect(label('启用 build').disabled).toBe(true);
    expect(label('Webhook build').disabled).toBe(false);
  },
);

test('a late read for a previous workspace cannot replace the selected workspace data', async () => {
  let complete;
  const old = await mock.getBusBackplane();
  vi.spyOn(api, 'getBusBackplane').mockImplementationOnce(() => new Promise((resolve) => { complete = resolve; }));
  await page('backplane');
  mock.setBusPreset('disabled');
  const next = { ...boot, setup: { ...boot.setup, discoveryId: 'other' } };
  await page('backplane', next);
  expect(get('.pipe-toolbar').textContent).toContain('未启用');
  await act(async () => complete(old));
  await tick();
  expect(get('.pipe-toolbar').textContent).toContain('未启用');
  expect(qc.getQueriesData({ queryKey: [...busScope(next), 'backplane'] }).filter(([, data]) => data)[0][1].busStatus.enabled).toBe(false);
});

test('a late exact-ID lookup or singleton response cannot change a newly selected target kind', async () => {
  const timeline = Promise.withResolvers();
  const singleton = Promise.withResolvers();
  const lookup = vi.spyOn(api, 'getTaskTimeline').mockImplementationOnce(() => timeline.promise);
  const pa = vi.spyOn(api, 'getHebi8Main').mockImplementationOnce(() => singleton.promise);
  const create = vi.spyOn(api, 'createBusSchedule');
  await page();
  await click(label('新建调度'));
  await type(label('调度标题'), 'Do not reroute');
  await choose('唤醒目标', '既有会话');
  await type(label('搜索会话'), 'id-exact');
  await tick();
  await click(button('按完整 ID 核对'));
  expect(lookup).toHaveBeenCalledWith('id-exact');
  await choose('唤醒目标', 'Hebi8 主线');
  expect(pa).toHaveBeenCalledTimes(1);
  await choose('唤醒目标', '发布到主题');
  await type(label('主题 ID'), 'daily:brief');
  await act(async () => {
    timeline.resolve(await mock.getTaskTimeline('cache'));
    singleton.resolve(await mock.getHebi8Main());
  });
  await tick();
  expect(label('主题 ID').value).toBe('daily:brief');
  await submit();
  expect(create.mock.calls[0][0]).toMatchObject({ target_kind: 'topic', target_id: 'daily:brief' });
});

test('presence draft survives face navigation, local dismissal and rest. Escape cancels it', async () => {
  const save = vi.spyOn(api, 'updateBusPresence');
  await page();
  await click(label('工作区状态 · 休眠'));
  await type(label('状态备注'), 'Unsent');
  await choose('选择工作区状态', '专注');
  await page('backplane');
  await status({ previewPhase: 'umbra' });
  expect(label('工作区状态 · 休眠').disabled).toBe(true);
  await status({ previewPhase: 'in-orbit' });
  await click(label('工作区状态 · 休眠'));
  expect(label('状态备注').value).toBe('Unsent');
  expect(label('选择工作区状态').textContent).toContain('专注');
  await key(label('状态备注'), 'Escape');
  await click(label('工作区状态 · 休眠'));
  expect(label('状态备注').value).toBe('明早继续');
  expect(save).not.toHaveBeenCalled();
});

test('subscription sampling keeps stale rows labeled, with unknown counts. First-load gaps offer a passive refresh', async () => {
  mock.setBusPreset('partial');
  await page('backplane');
  const section = label('信箱与事件');
  expect(section.textContent).toContain('订阅 · 暂不可达');
  expect(section.textContent).toContain('订阅 未知 · 积压 未知');
  mock.setBusPreset('normal');
  await click(button('刷新采样', section));
  await click(label('个人 ADE 视觉与无感漫游', section));
  expect(section.textContent).toContain('webhook:build');
  mock.setBusPreset('partial');
  await refresh();
  expect(section.textContent).toContain('订阅 · 暂不可达 · 上次更新');
  expect(section.textContent).toContain('webhook:build');
  expect(section.textContent).toContain('订阅 未知 · 积压 未知');
});

test('suspended source saves cannot close a different draft and failures keep retryable local input', async () => {
  const request = Promise.withResolvers();
  vi.spyOn(api, 'upsertBusRSS').mockImplementationOnce(() => request.promise);
  await page();
  await click(label('新建外部管道源'));
  await click(button('RSS/Atom'));
  await type(label('订阅源地址'), 'https://example.com/next.xml');
  await submit();
  await click(label('新建外部管道源'));
  await click(label('新建外部管道源'));
  await click(button('HMAC Webhook'));
  await type(label('来源 ID'), 'still-here');
  await act(async () => request.resolve(await mock.upsertBusRSS({
    feed_url: 'https://example.com/next.xml', enabled: false, title: 'Next', poll_interval_sec: 900,
  })));
  await tick();
  expect(label('来源 ID').value).toBe('still-here');
  expect(label('RSS Next')).not.toBeNull();
  const pass = label('HMAC 密钥');
  await type(pass, 'fixture-only');
  vi.spyOn(api, 'upsertBusWebhook').mockRejectedValueOnce(new ApiError(400, 'ERR_INVALID_INPUT', '检查来源'));
  await submit();
  expect(pass.value).toBe('fixture-only');
  expect(form().textContent).toContain('检查来源');
  expect(form().textContent).not.toContain('fixture-only');
  await click(button('取消', form()));
  expect(pass.value).toBe('');
});

test('switches selected tab with the keyboard while preserving independent scroll offsets, filters and disclosures', async () => {
  await page();
  await click(label('Webhook build'));
  await type(label('筛选当前视角'), 'build');
  const scroll = get('.page-scroll');
  const move = async (position) => act(async () => {
    scroll.scrollTop = position;
    scroll.dispatchEvent(new Event('scroll'));
  });
  await move(91);
  await key(get('#tab-listeners'), 'ArrowRight');
  expect(location.hash).toBe('#/pipelines?view=runs');
  await page('runs');
  expect(document.activeElement).toBe(get('#tab-runs'));
  await type(label('筛选当前视角'), 'cache');
  await move(305);
  await key(get('#tab-runs'), 'ArrowLeft');
  expect(location.hash).toBe('#/pipelines?view=listeners');
  await page();
  expect(scroll.scrollTop).toBe(91);
  expect(label('Webhook build').getAttribute('aria-expanded')).toBe('true');
  expect(label('筛选当前视角').value).toBe('build');
  await page('runs');
  expect(scroll.scrollTop).toBe(305);
  expect(label('筛选当前视角').value).toBe('cache');
});

test('first settled request does not replace active tickets with an empty or unavailable daemon projection', async () => {
  await page('listeners');
  const pending = Promise.withResolvers();
  vi.spyOn(api, 'getBusBackplane').mockImplementationOnce(() => pending.promise);
  await page('runs');
  expect(get('#pipe-settled')).toBeNull();
  expect(get('#pipe-failed').textContent).toContain('投递失败');
  mock.setBusPreset('unhealthy');
  await act(async () => pending.resolve(await mock.getBusBackplane({ includeSettled: true })));
  await tick();
  expect(get('#pipe-failed').textContent).toContain('投递失败');
  expect(label('唤醒与投递').textContent).toContain('上次更新');
  expect(get('#pipe-settled')).toBeNull();
});

test('the marked entry lands on unresolved alerts and links to the affected conversation', async () => {
  mock.setBusPreset('hop');
  await page('attention');
  const active = get('#panel-attention');
  expect(get('[role=tab][aria-selected=true]').textContent).toBe('待处理');
  expect(all('.pipe-issue', active)).toHaveLength(2);
  expect(active.textContent).toContain('分屏自动回传已熔断');
  expect(active.textContent).not.toContain('唤醒票据已隔离');
  expect(get('a[href="#/t/spacing"]', active).textContent).toBe('查看会话');
  await type(label('筛选当前视角'), 'no such task');
  expect(active.textContent).toContain('没有匹配');
  expect(all('.pipe-issue', active)).toHaveLength(0);
});

test('RSS and delivery actions open their exact source and ticket, with no hidden nonzero groups', async () => {
  mock.setBusPreset('failed');
  await page('attention');
  const active = get('#panel-attention');
  expect(all('.pipe-issue', active)).toHaveLength(4);
  await click(button('检查来源', active));
  expect(location.hash).toBe('#/pipelines?view=listeners');
  await page();
  expect(label('RSS 潮汐观测站').getAttribute('aria-expanded')).toBe('true');
  await page('attention');
  await click(button('查看记录', active));
  expect(location.hash).toBe('#/pipelines?view=runs');
  await page('runs');
  expect(label('票据 wake-dead').getAttribute('aria-expanded')).toBe('true');
  expect(get('#pipe-pending').textContent).toContain('等待认领');
  expect(get('#pipe-settled').textContent).toContain('执行中');
  expect(get('#pipe-settled').textContent).toContain('已跳过');
  expect(get('#pipe-settled').textContent).toContain('已投递');
  await type(label('筛选当前视角'), 'no such ticket');
  expect(all('#panel-runs .pipe-ticket')).toHaveLength(0);
  expect(get('#panel-runs').textContent).toContain('没有匹配的投递记录');
  expect(get('#panel-runs').textContent).not.toContain('投递失败 · 1');
});

test('jumping to a failing feed preserves an unrelated source draft', async () => {
  await page('listeners');
  await click(label('新建外部管道源'));
  await click(button('HMAC Webhook'));
  await type(label('来源 ID'), 'draft-hook');
  await page('attention');
  await click(button('检查来源', get('#panel-attention')));
  await page('listeners');
  expect(document.activeElement).toBe(label('RSS 潮汐观测站'));
  expect(label('来源 ID').value).toBe('draft-hook');
});

test('opening another source keeps both new and modified feed drafts', async () => {
  await page();
  await click(label('新建外部管道源'));
  await click(button('RSS/Atom'));
  await type(label('来源标题'), 'New feed');
  await click(label('RSS 潮汐观测站'));
  const feed = row('RSS 潮汐观测站');
  await click(button('编辑', feed));
  await type(label('来源标题', feed), 'Edited feed');
  await click(label('Webhook build'));
  expect(label('来源标题').value).toBe('New feed');
  expect(get('.pipe-detail', feed).hidden).toBe(true);
  await click(label('RSS 潮汐观测站'));
  expect(label('来源标题', feed).value).toBe('Edited feed');
});

test('a topic subscription keeps its target and filter across source and view changes', async () => {
  const subscribe = vi.spyOn(api, 'subscribeBusTopic');
  await page();
  await click(label('RSS Orbit 发布记录'));
  const source = () => row('RSS Orbit 发布记录');
  await click(button('新增订阅', source()));
  await choose('唤醒目标', '自动新建项目线程');
  await choose('目标项目', 'hebi8-Orbit');
  await choose('唤醒模式', '符合条件时唤醒');
  await type(label('过滤条件'), 'release');
  await click(label('Webhook build'));
  await page('runs');
  await page('listeners');
  await click(label('RSS Orbit 发布记录'));
  expect(button('新增订阅', source()).disabled).toBe(true);
  expect(label('过滤条件').value).toBe('release');
  expect(subscribe).not.toHaveBeenCalled();
  await submit();
  expect(subscribe).toHaveBeenCalledWith(expect.objectContaining({
    mailbox_id: 'spawn:orbit', wake_mode: 'match', wake_filter: 'release',
  }));
  expect(label('过滤条件')).toBeNull();
  expect(source().textContent).toContain('新建线程 · hebi8-Orbit');
});

test.each([
  ['新建调度', '调度标题', '工作日晨报'],
  ['新建唤醒规则', '唤醒规则标题', '门 A · 缓存验收'],
])('%s protects the open draft from copying an existing rule', async (add, title, source) => {
  await page();
  await click(label(add));
  await type(label(title), 'Keep');
  await click(label(source));
  const copy = button('复制为新草稿', row(source));
  expect(copy.disabled).toBe(true);
  await click(copy);
  expect(label(title).value).toBe('Keep');
  await click(button('取消', form()));
  expect(copy.disabled).toBe(false);
  await click(copy);
  expect(label(title).value).toBe(source);
});

test('disabled and partial sampling never claim that all pending issues are clear', async () => {
  mock.setBusPreset('disabled');
  await page('attention');
  expect(get('#panel-attention').textContent).not.toContain('暂无需要处理');
  mock.setBusPreset('normal');
  await refresh();
  expect(get('#panel-attention').textContent).toContain('暂无需要处理');
});
