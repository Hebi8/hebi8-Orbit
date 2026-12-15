// @vitest-environment happy-dom
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { MachinesPopover } from '../src/components/MachinesPopover';
import { api } from '../src/lib/api';
import { composerDrafts } from '../src/lib/drafts';
import { ArchivedPage } from '../src/pages/ArchivedPage';
import { ArtifactsPage } from '../src/pages/ArtifactsPage';
import { NewThreadPage } from '../src/pages/NewThreadPage';
import { SettingsMachinesSection } from '../src/pages/settings/SettingsMachinesSection';
import { createPreviewApi } from '../src/preview/api';
import { RightCard } from '../src/session/RightCard';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;
const live = { ...api };
let root, host, client, boot;
const get = (selector) => host.querySelector(selector);
const all = (selector) => [...host.querySelectorAll(selector)];
const tick = (ms = 10) => act(async () => vi.advanceTimersByTimeAsync(ms));
const click = (el) => act(async () => (typeof el === 'string' ? get(el) : el).click());
const key = (el, name) => act(async () => el.dispatchEvent(new KeyboardEvent('keydown', { key: name, bubbles: true, cancelable: true })));
const type = (selector, text) => act(async () => {
  const el = get(selector);
  Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(el, text);
  el.dispatchEvent(new Event('input', { bubbles: true }));
});
const choose = async (label, text) => {
  await click('[aria-label="' + label + '"]');
  await click(all('[role="menuitemradio"]').find((el) => el.textContent.startsWith(text)));
  await tick();
};
const render = async (view) => {
  await act(async () => root.render(h(QueryClientProvider, { client }, view)));
  await tick();
};

beforeEach(async () => {
  vi.useFakeTimers();
  vi.spyOn(document, 'hidden', 'get').mockReturnValue(false);
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  store.setState({ curfewActive: false, previewPhase: null, wsStatus: 'live', review: null });
  Object.assign(api, createPreviewApi(Date.now(), true));
  boot = await api.bootstrap();
  client.setQueryData(['bootstrap'], boot);
});

afterEach(async () => {
  await act(async () => root.unmount());
  client.clear();
  host.remove();
  composerDrafts.clear('new-thread');
  localStorage.clear();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  Object.assign(api, live);
  vi.useRealTimers();
});

test('artifact project, kind and case-folded path/title filters intersect without changing order or review identity', async () => {
  const items = await api.listGlobalArtifacts();
  items[2].openAnnotations = 4;
  const read = vi.spyOn(api, 'listGlobalArtifacts').mockResolvedValue(items);
  await render(h(ArtifactsPage, { projects: boot.projects }));
  expect(get('select')).toBeNull();
  const titles = () => all('.dlv-title').map((el) => el.textContent);
  expect(titles()).toEqual(items.map((item) => item.title));
  await type('input[type=search]', '  NOteS ');
  expect(titles()).toEqual(['roaming-notes.md', 'palette-notes.md']);
  await click(all('.art-filter-btn')[1]);
  await choose('按项目筛选', 'Field Notes');
  await type('input[type=search]', '  STUDIES/  ');
  expect(titles()).toEqual(['palette-notes.md']);
  expect(get('.comment-count-badge').textContent).toBe('4');
  await click('.dlv-card');
  expect(store.getState().review).toEqual({ tab: 'art', taskId: 'palette', deliveryId: 'swatches', artifactId: items[2].artifactId });
  await click(all('.art-filter-btn')[2]);
  expect(titles()).toEqual([]);
  expect(host.textContent).toContain('没有匹配');
  await click('.quiet-alone button');
  expect(titles()).toEqual(items.map((item) => item.title));
  expect(get('input[type=search]').value).toBe('');
  expect(read).toHaveBeenCalledTimes(1);
  await act(async () => client.setQueryData(['global-artifacts'], []));
  await tick();
  expect(host.textContent).toContain('还没有归档的 Artifacts');
  expect(get('.quiet-alone button')).toBeNull();
});

test('archive switches query keys, shows removed machines, clears chips, and refreshes counts on restore', async () => {
  const read = vi.spyOn(api, 'listTasksWithMeta');
  await render(h(ArchivedPage, { boot }));
  await choose('按项目筛选', 'Field Notes');
  expect(all('.arch-row')).toHaveLength(2);
  await choose('执行机器', 'retired-node');
  expect(read).toHaveBeenLastCalledWith(expect.objectContaining({ machineId: 'retired-node', projectId: 'notes', limit: 200, topLevelOnly: true }));
  expect(all('.arch-row')).toHaveLength(1);
  expect(get('.arch-row-title').textContent).toBe('海岸日记');
  expect(all('.arch-chips button')).toHaveLength(2);
  await type('.arch-search-in', '  海岸 ');
  await tick(149);
  expect(read.mock.calls.at(-1)[0].q).toBeUndefined();
  await tick(10);
  expect(read.mock.calls.at(-1)[0].q).toBe('海岸');
  await click('[aria-label="清除项目筛选"]');
  await tick();
  expect(all('.arch-chips button')).toHaveLength(1);
  expect(read.mock.calls.at(-1)[0].projectId).toBeUndefined();
  await click('.arch-row-acts .btn');
  await tick();
  expect(host.textContent).toContain('没有匹配');
  await click('[aria-label="执行机器"]');
  expect(get('.arch-drop-cnt').textContent).toBe('3');
  await key(document.activeElement, 'Escape');
  await click('[aria-label="清除机器筛选"]');
  expect(get('.arch-chips')).toBeNull();
  await type('.arch-search-in', '');
  await tick(165);
  await tick();
  expect(all('.arch-row')).toHaveLength(3);
  await choose('排序方式', '按名称');
  expect(read).toHaveBeenLastCalledWith(expect.objectContaining({ sort: 'title', machineId: undefined }));
});

test('archive transport encodes machineId and preserves machine metadata', async () => {
  const data = { tasks: [], totalCount: 7, machineCounts: { 'aux-node': 3 } };
  const fetch = vi.fn().mockResolvedValue(new Response(JSON.stringify(data)));
  vi.stubGlobal('fetch', fetch);
  expect(await live.listTasksWithMeta({ machineId: 'aux-node', archived: 'only', topLevelOnly: true })).toEqual(data);
  const url = new URL(fetch.mock.calls[0][0], 'https://orbit.example.ts.net');
  expect(url.pathname).toBe('/api/tasks');
  expect(Object.fromEntries(url.searchParams)).toEqual({ machineId: 'aux-node', archived: 'only', topLevelOnly: '1' });
});

test.each(['popover', 'settings'])('%s renders independent queue and approval facts and polls only while visible', async (surface) => {
  const refresh = vi.spyOn(api, 'listMachines');
  const props = { machines: boot.machines, hubHost: boot.setup.hubHost };
  await render(surface === 'popover' ? h(MachinesPopover, props) : h(SettingsMachinesSection, { ...props, expandedMachine: '' }));
  const rows = all(surface === 'popover' ? '.node-row-wrap' : '.set-mach-card');
  expect(rows).toHaveLength(5);
  expect(rows[0].querySelector('.runner-spool')).toBeNull();
  expect(rows[1].textContent).toContain('Outbox 待确认 3 · 总线待补传 2');
  expect(rows[2].textContent).toContain('最后采样');
  expect(rows[2].textContent).toContain('总线未上报');
  expect(rows[2].textContent).toContain('审批结果未知，需核对');
  expect(rows[2].textContent).not.toContain('重试');
  expect(rows[3].textContent).toContain('队列未上报');
  expect(rows[4].querySelector('.runner-spool')).toBeNull();
  expect(all('.runner-spool')).toHaveLength(3);
  expect(refresh).toHaveBeenCalledTimes(1);
  const updated = structuredClone(boot.machines);
  updated[1].spool.outboxPending = 0;
  updated[1].spool.busSpoolPending = 0;
  updated[1].spool.uncertainApprovalCount = 1;
  refresh.mockResolvedValue(updated);
  await tick(14_980);
  expect(refresh).toHaveBeenCalledTimes(1);
  await tick(25);
  expect(refresh).toHaveBeenCalledTimes(2);
  expect(rows[1].querySelector('.runner-spool').textContent).toBe('审批结果未知，需核对');
  await render(null);
  await tick(30_000);
  expect(refresh).toHaveBeenCalledTimes(2);
});

test('RightCard keeps legacy anchors copyable and read-only with a keyboard menu for new sources', async () => {
  const tl = await api.getTaskTimeline('lunar');
  const copy = vi.spyOn(navigator.clipboard, 'writeText').mockResolvedValue();
  const attach = vi.spyOn(api, 'addSource');
  await render(h(RightCard, { tl, machines: boot.machines, onOpenBoard: vi.fn() }));
  for (const source of tl.sources) {
    const row = get('.frow[title="' + source.uriOrRef + '"]');
    expect(row.textContent).toContain(source.label);
    await click(row.querySelector('[title="复制完整引用"]'));
    expect(copy).toHaveBeenLastCalledWith(source.uriOrRef);
    if (source.kind === 'nmem') expect(row.querySelectorAll('button')).toHaveLength(1);
    else expect(row.querySelector('[title="移除"]')).not.toBeNull();
  }
  await click('[aria-label="添加参考来源"]');
  expect(get('select')).toBeNull();
  const trigger = get('[aria-label="来源类型"]');
  await key(trigger, 'ArrowDown');
  expect(all('[role=menuitemradio]').map((item) => item.textContent)).toEqual(['链接', '文件', 'h8s 决策', 'h8c 原片']);
  await key(document.activeElement, 'End');
  expect(document.activeElement.textContent).toBe('h8c 原片');
  await key(document.activeElement, 'Escape');
  expect(document.activeElement).toBe(trigger);
  expect(get('[role=menu]')).toBeNull();
  await choose('来源类型', 'h8c');
  await type('[aria-label="来源引用"]', 'h8c://node/agent:session#id-1');
  expect(get('.srcform [type=submit]').disabled).toBe(true);
  await type('[aria-label="来源引用"]', '  h8c://mac-node/agent:session#id7  ');
  await click('.srcform [type=submit]');
  await tick();
  expect(attach).toHaveBeenCalledWith('lunar', {
    kind: 'h8c', label: 'h8c://mac-node/agent:session#id7', uriOrRef: 'h8c://mac-node/agent:session#id7',
  });
  await act(async () => store.setState({ previewPhase: 'umbra' }));
  expect(get('[aria-label="添加参考来源"]')).toBeNull();
  expect(get('[title="移除"]')).toBeNull();
  expect(all('[title="复制完整引用"]')).toHaveLength(3);
});

test('legacy saved chips and unfinished legacy editor references require explicit resolution, failed creation keeps the draft', async () => {
  const create = vi.spyOn(api, 'createTask').mockRejectedValueOnce(new Error('offline'));
  const link = { kind: 'link', label: 'Link', uriOrRef: 'https://example.com' };
  const legacy = { kind: 'nmem', label: 'Old', uriOrRef: 'nmem://mem/old' };
  const transcript = { kind: 'h8c', label: 'Session', uriOrRef: 'h8c://hub-node/agent:session#id8' };
  localStorage.setItem('orbit.draft.v1.new-thread', JSON.stringify({ draft: {
    text: 'Start a task', refIds: [],
    fields: { sources: [link, legacy, transcript], srcKind: 'nmem', srcUri: 'nmem://mem/unfinished', srcLabel: 'Pending' },
  } }));
  await render(h(NewThreadPage, { boot, mode: 'project', projectId: 'orbit' }));
  expect(all('.nt-src-chip')).toHaveLength(4);
  expect(get('.send-icon-btn').disabled).toBe(true);
  await key(get('textarea'), 'Enter');
  expect(create).not.toHaveBeenCalled();
  await click('[aria-label="移除 Pending"]');
  expect(get('.send-icon-btn').disabled).toBe(true);
  await click(all('.nt-src-chip button').find((el) => el.textContent === '重选'));
  await click('[aria-label="来源类型"]');
  expect(all('[role=menuitemradio]').map((item) => item.textContent)).toEqual(['链接', '文件', 'h8s 决策', 'h8c 原片']);
  await key(document.activeElement, 'Escape');
  expect(get('.nt-pop-form')).not.toBeNull();
  await type('[aria-label="来源引用"]', 'note://');
  expect(get('.nt-pop-form .pri').disabled).toBe(true);
  await type('[aria-label="来源引用"]', ' note://new ');
  await click('.nt-pop-form .pri');
  expect(get('.send-icon-btn').disabled).toBe(false);
  await click('.send-icon-btn');
  await tick();
  expect(create.mock.calls[0][1].sources).toEqual([link, { kind: 'h8s', label: 'Old', uriOrRef: 'note://new' }, transcript]);
  expect(composerDrafts.get('new-thread').text).toBe('Start a task');
  expect(composerDrafts.get('new-thread').fields.sources.map((s) => s.kind)).toEqual(['link', 'h8s', 'h8c']);
  expect(get('textarea').value).toBe('Start a task');
  await click('.send-icon-btn');
  await tick();
  expect(create).toHaveBeenCalledTimes(2);
  expect(composerDrafts.get('new-thread')).toEqual({ text: '', refIds: [] });
  expect(localStorage.getItem('orbit.draft.v1.new-thread')).toBeNull();
  expect(get('.nt-src-chip')).toBeNull();
});

test('a late successful create does not clear a replacement draft', async () => {
  const pending = Promise.withResolvers();
  vi.spyOn(api, 'createTask').mockReturnValueOnce(pending.promise);
  composerDrafts.set('new-thread', { text: 'First task', refIds: [] });
  await render(h(NewThreadPage, { boot, mode: 'project', projectId: 'orbit' }));
  await click('.send-icon-btn');
  const replacement = { text: 'Next task', refIds: [] };
  composerDrafts.set('new-thread', replacement);
  await act(async () => pending.resolve({ task: { taskId: 'first' }, created: true }));
  await tick();
  expect(composerDrafts.get('new-thread')).toEqual(replacement);
});
