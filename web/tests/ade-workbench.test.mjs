// @vitest-environment happy-dom
import { act, createElement as h, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { MachinesPopover } from '../src/components/MachinesPopover';
import { Sidebar } from '../src/components/Sidebar';
import { api } from '../src/lib/api';
import { composerDrafts } from '../src/lib/drafts';
import { ArchivedPage } from '../src/pages/ArchivedPage';
import { ArtifactsPage } from '../src/pages/ArtifactsPage';
import { NewThreadPage } from '../src/pages/NewThreadPage';
import { SettingsMachinesSection } from '../src/pages/settings/SettingsMachinesSection';
import { createPreviewApi } from '../src/preview/api';
import { ChildSessionRow } from '../src/session/ChildSessionRow';
import { RightCard } from '../src/session/RightCard';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';
import { CodeReviewPane } from '../src/windows/CodeReviewPane';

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
  store.setState({ curfewActive: false, previewPhase: null, wsStatus: 'live', review: null, pinnedProjects: {}, pinnedTasks: {}, lastNewEnv: null });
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
  expect(host.textContent).toContain('还没有归档的产物');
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
  await render(h(RightCard, { tl, boot }));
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

test('main RightCard & CodeReviewPane switch step/total, guard old-side cross-base comments, and toggle Checkpoint', async () => {
  const tl = await api.getTaskTimeline('lunar');
  const summary = {
    available: true, source: 'worktree', totalBaseSha: 'base_total', stepBaseSha: 'base_step', headSha: 'head_now',
    hasPriorCheckpoint: true, isCheckpointed: false, canUndoCheckpoint: false,
    stepFilesChanged: 1, stepInsertions: 3, stepDeletions: 1,
    totalFilesChanged: 2, totalInsertions: 12, totalDeletions: 4,
  };
  tl.codeReview = summary;
  await render(h(RightCard, { tl, boot }));
  expect(get('[data-diff-scope="step"]').textContent).toContain('本步 · 1 个文件');
  expect(get('[data-diff-scope="step"]').textContent).toContain('+3 −1');
  expect(get('[data-diff-scope="total"]').textContent).toContain('累计 · 2 个文件');
  expect(get('[data-diff-scope="total"]').textContent).toContain('+12 −4');
  await click('[data-diff-scope="total"]');
  expect(store.getState().review).toEqual({ tab: 'code', taskId: 'lunar', codeScope: 'total' });
  await click('[data-diff-scope="step"]');
  expect(store.getState().review).toEqual({ tab: 'code', taskId: 'lunar', codeScope: 'step' });

  const fileA = { path: 'notes/a.txt', status: 'M', insertions: 3, deletions: 1, binary: false };
  const fileB = { path: 'notes/b.txt', status: 'A', insertions: 9, deletions: 3, binary: false };
  const diffText = 'diff --git a/notes/a.txt b/notes/a.txt\n--- a/notes/a.txt\n+++ b/notes/a.txt\n@@ -1,1 +1,1 @@\n-before\n+after\n';
  const annotations = [
    {
      annotationId: 'ann-old', projectId: 'orbit', taskId: 'lunar', deliveryId: '', source: 'diff_drawer',
      status: 'open', createdAt: 1, body: 'Old-side step note',
      anchor: { path: 'notes/a.txt', side: 'old', startLine: 1, endLine: 1, baseSha: 'base_step', headSha: 'head_now' },
    },
    {
      annotationId: 'ann-new', projectId: 'orbit', taskId: 'lunar', deliveryId: '', source: 'diff_drawer',
      status: 'open', createdAt: 2, body: 'New-side shared note',
      anchor: { path: 'notes/a.txt', side: 'new', startLine: 1, endLine: 1, baseSha: 'base_step', headSha: 'head_now' },
    },
  ];
  const getReview = vi.spyOn(api, 'getTaskReview').mockImplementation(async (_id, scope = 'step') => ({
    taskId: 'lunar', scope, baseSha: scope === 'total' ? 'base_total' : 'base_step', headSha: 'head_now',
    summary: { ...summary }, diffFiles: scope === 'total' ? [fileA, fileB] : [fileA], annotations,
  }));
  const getDiff = vi.spyOn(api, 'getTaskReviewDiff').mockImplementation(async (_id, file, scope = 'step') => ({
    taskId: 'lunar', scope, baseSha: scope === 'total' ? 'base_total' : 'base_step', headSha: 'head_now',
    file, files: scope === 'total' ? [fileA, fileB] : [fileA], diffText,
  }));
  const cpSpy = vi.spyOn(api, 'checkpointTaskReview').mockImplementation(async () => {
    summary.isCheckpointed = true;
    summary.canUndoCheckpoint = true;
    return { taskId: 'lunar', checkpointSha: 'head_now', isCheckpointed: true, canUndoCheckpoint: true, summary: { ...summary } };
  });
  const uncpSpy = vi.spyOn(api, 'uncheckpointTaskReview').mockImplementation(async () => {
    summary.isCheckpointed = false;
    summary.canUndoCheckpoint = false;
    return { taskId: 'lunar', isCheckpointed: false, canUndoCheckpoint: false, summary: { ...summary } };
  });

  function Harness() {
    const [scope, setScope] = useState('step');
    return h(CodeReviewPane, { taskId: 'lunar', codeScope: scope, onChangeCodeScope: setScope, tl, boot, onClose: () => {} });
  }
  await render(h(Harness));
  expect(get('.rev-ver')).toBeNull();
  expect(get('.rev-stat').textContent).toContain('+3 −1');
  expect(all('.gh-comment-wrap').map((el) => el.textContent)).toEqual([
    expect.stringContaining('Old-side step note'),
    expect.stringContaining('New-side shared note'),
  ]);

  await click(all('.rev-scope-seg button')[1]);
  await tick();
  expect(getReview).toHaveBeenLastCalledWith('lunar', 'total');
  expect(getDiff).toHaveBeenLastCalledWith('lunar', 'notes/a.txt', 'total');
  expect(get('.rev-stat').textContent).toContain('+12 −4');
  expect(all('.gh-comment-wrap').map((el) => el.textContent)).toEqual([expect.stringContaining('New-side shared note')]);
  await click('.rail-cmt-toggle');
  expect(all('.rail-cmt-item')).toHaveLength(2);
  expect(get('.rail-cmt-pop').textContent).toContain('Old-side step note');

  await click('.btn-checkpoint');
  await tick();
  expect(cpSpy).toHaveBeenCalledWith('lunar');
  expect(get('.btn-checkpoint').textContent).toContain('已 Check · 撤销');
  await click('.btn-checkpoint');
  await tick();
  expect(uncpSpy).toHaveBeenCalledWith('lunar');
  expect(get('.btn-checkpoint').textContent).toContain('Checkpoint');
});

test('ChildSessionRow keeps single trailing StatusMark in .frow and opens child net total review', async () => {
  const parentTl = await api.getTaskTimeline('lunar');
  const child = { ...parentTl.children.find((c) => c.taskId === 'cache'), filesChanged: 2, insertions: 18, deletions: 5 };
  await render(h(ChildSessionRow, { child, siblings: parentTl.children, mark: 'ready', onOpen: () => {} }));
  const rowBtn = get('.child-row .frow');
  expect(rowBtn.children).toHaveLength(2);
  expect(rowBtn.lastElementChild.classList.contains('smark')).toBe(true);
  const diffBtn = get('.child-relations [data-child-code-diff="cache"]');
  expect(diffBtn.textContent).toContain('+18 −5');
  await click(diffBtn);
  expect(store.getState().review).toEqual({ tab: 'code', taskId: 'cache', codeScope: 'total' });

  const childTl = await api.getTaskTimeline('cache');
  childTl.codeReview = {
    available: true, source: 'worktree', totalBaseSha: 'c_base', stepBaseSha: 'c_base', headSha: 'c_head',
    hasPriorCheckpoint: true, stepFilesChanged: 1, stepInsertions: 4, stepDeletions: 1,
    totalFilesChanged: 2, totalInsertions: 18, totalDeletions: 5,
  };
  await render(h(RightCard, { tl: childTl, boot }));
  expect(get('[data-diff-scope="step"]')).toBeNull();
  expect(get('[data-diff-scope="total"]').textContent).toContain('2 个文件');
  expect(get('[data-diff-scope="total"]').textContent).toContain('+18 −5');
  const getReview = vi.spyOn(api, 'getTaskReview').mockResolvedValue({
    taskId: 'cache', scope: 'total', baseSha: 'c_base', headSha: 'c_head',
    summary: childTl.codeReview, diffFiles: [], annotations: [],
  });
  await render(h(CodeReviewPane, { taskId: 'cache', codeScope: 'step', onChangeCodeScope: () => {}, tl: childTl, boot, onClose: () => {} }));
  expect(get('.rev-scope-seg')).toBeNull();
  expect(getReview).toHaveBeenCalledWith('cache', 'total');
});

test('CodeReviewPane pins draft/inline SHAs against displayed diff, keeps pending comments drawer on empty step, and shows diff fetch errors', async () => {
  const tl = await api.getTaskTimeline('lunar');
  const fileA = { path: 'notes/a.txt', status: 'M', insertions: 1, deletions: 1, binary: false };
  const diffA = 'diff --git a/notes/a.txt b/notes/a.txt\n--- a/notes/a.txt\n+++ b/notes/a.txt\n@@ -1,1 +1,1 @@\n-oldA\n+newA\n';
  const diffB = 'diff --git a/notes/a.txt b/notes/a.txt\n--- a/notes/a.txt\n+++ b/notes/a.txt\n@@ -1,1 +1,1 @@\n-oldB\n+newB\n';
  let reviewResp = {
    taskId: 'lunar', scope: 'step', baseSha: 'baseA', headSha: 'headA',
    summary: {
      available: true, source: 'worktree', totalBaseSha: 'base0', stepBaseSha: 'baseA', headSha: 'headA',
      hasPriorCheckpoint: true, stepFilesChanged: 1, stepInsertions: 1, stepDeletions: 1,
      totalFilesChanged: 1, totalInsertions: 1, totalDeletions: 1,
    },
    diffFiles: [fileA],
    annotations: [
      {
        annotationId: 'ann-headA', projectId: 'orbit', taskId: 'lunar', deliveryId: '', source: 'diff_drawer',
        status: 'open', createdAt: 1, body: 'New-side headA note',
        anchor: { path: 'notes/a.txt', side: 'new', startLine: 1, endLine: 1, baseSha: 'baseA', headSha: 'headA' },
      },
    ],
  };
  let nextDiff = null;
  let diffResp = { taskId: 'lunar', scope: 'step', baseSha: 'baseA', headSha: 'headA', file: 'notes/a.txt', files: [fileA], diffText: diffA };
  vi.spyOn(api, 'getTaskReview').mockImplementation(async () => structuredClone(reviewResp));
  vi.spyOn(api, 'getTaskReviewDiff').mockImplementation(async () => (nextDiff ? nextDiff.promise : structuredClone(diffResp)));
  const createAnn = vi.spyOn(api, 'createTaskReviewAnnotation').mockImplementation(async (_id, req) => ({
    annotation: {
      annotationId: 'ann-created', projectId: 'orbit', taskId: 'lunar', deliveryId: '', source: 'diff_drawer',
      status: 'open', createdAt: 3, body: req.body, anchor: req.anchor,
    },
    created: true,
  }));

  await render(h(CodeReviewPane, { taskId: 'lunar', codeScope: 'step', onChangeCodeScope: () => {}, tl, boot, onClose: () => {} }));
  expect(get('.gh-comment-wrap').textContent).toContain('New-side headA note');

  // Open draft on oldA (baseA/headA), then let summary advance to baseB/headB while diffQ is still pending on oldA.
  await click('button[data-diff-side="old"][data-diff-line="1"]');
  const ta = get('.gh-draft-inner textarea');
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set.call(ta, 'Pin to oldA');
    ta.dispatchEvent(new Event('input', { bubbles: true }));
  });
  nextDiff = Promise.withResolvers();
  reviewResp = {
    ...reviewResp, baseSha: 'baseB', headSha: 'headB',
    summary: { ...reviewResp.summary, stepBaseSha: 'baseB', headSha: 'headB' },
    annotations: [
      ...reviewResp.annotations,
      {
        annotationId: 'ann-headB', projectId: 'orbit', taskId: 'lunar', deliveryId: '', source: 'diff_drawer',
        status: 'open', createdAt: 2, body: 'New-side headB note',
        anchor: { path: 'notes/a.txt', side: 'new', startLine: 1, endLine: 1, baseSha: 'baseB', headSha: 'headB' },
      },
    ],
  };
  await act(async () => {
    await client.invalidateQueries({ queryKey: ['task-review', 'lunar'] });
    void client.invalidateQueries({ queryKey: ['task-review-diff', 'lunar'] });
  });
  await tick();
  // Stale diff still displays headA, so headB note must not mount inline yet, and draft submits pinned baseA/headA.
  expect(all('.gh-comment-wrap:not(.gh-comment-draft)').map((el) => el.textContent)).toEqual([
    expect.stringContaining('New-side headA note'),
  ]);
  await click('.gh-draft-foot .pri');
  await tick();
  expect(createAnn.mock.calls[0][1].anchor).toMatchObject({ side: 'old', baseSha: 'baseA', headSha: 'headA' });

  // Once diff refreshes to baseB/headB, headA right-side note is guarded off inline while headB note mounts.
  diffResp = { taskId: 'lunar', scope: 'step', baseSha: 'baseB', headSha: 'headB', file: 'notes/a.txt', files: [fileA], diffText: diffB };
  const pendingDiff = nextDiff;
  nextDiff = null;
  await act(async () => pendingDiff.resolve(structuredClone(diffResp)));
  await tick();
  expect(all('.gh-comment-wrap').map((el) => el.textContent)).toEqual([expect.stringContaining('New-side headB note')]);

  // Open an uncommitted old-side draft on baseB/headB; advancing only headSha -> headC (baseB unchanged)
  // MUST keep the open old-side draft editor and typed body intact while pinning original headB on submit!
  await click('button[data-diff-side="old"][data-diff-line="1"]');
  const oldDraftTa = get('.gh-draft-inner textarea');
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set.call(oldDraftTa, 'Keep old-side draft alive');
    oldDraftTa.dispatchEvent(new Event('input', { bubbles: true }));
  });
  reviewResp = {
    ...reviewResp, baseSha: 'baseB', headSha: 'headC',
    summary: { ...reviewResp.summary, stepBaseSha: 'baseB', headSha: 'headC' },
  };
  diffResp = { taskId: 'lunar', scope: 'step', baseSha: 'baseB', headSha: 'headC', file: 'notes/a.txt', files: [fileA], diffText: diffB };
  await act(async () => {
    await client.invalidateQueries({ queryKey: ['task-review', 'lunar'] });
    await client.invalidateQueries({ queryKey: ['task-review-diff', 'lunar'] });
  });
  await tick();
  expect(get('.gh-draft-inner textarea')?.value).toBe('Keep old-side draft alive');
  await click('.gh-draft-foot .pri');
  await tick();
  expect(createAnn.mock.calls[1][1].anchor).toMatchObject({ side: 'old', baseSha: 'baseB', headSha: 'headB' });

  // Empty step after Checkpoint still exposes pending comments rail drawer & toggle.
  reviewResp = {
    ...reviewResp, diffFiles: [],
    summary: { ...reviewResp.summary, isCheckpointed: true, stepFilesChanged: 0, stepInsertions: 0, stepDeletions: 0 },
  };
  await act(async () => { await client.invalidateQueries({ queryKey: ['task-review', 'lunar'] }); });
  await tick();
  expect(get('.rail-cmt-toggle')).not.toBeNull();
  await click('.rail-cmt-toggle');
  expect(all('.rail-cmt-item')).toHaveLength(2);

  // File diff fetch failure renders an explicit error instead of claiming binary/no diff.
  reviewResp = { ...reviewResp, diffFiles: [fileA] };
  vi.spyOn(api, 'getTaskReviewDiff').mockRejectedValueOnce(new Error('git diff failed'));
  await act(async () => {
    client.removeQueries({ queryKey: ['task-review-diff', 'lunar'] });
    await client.invalidateQueries({ queryKey: ['task-review', 'lunar'] });
  });
  await tick();
  expect(get('.diffpane .bad-t').textContent).toContain('载入 Diff 失败：git diff failed');
});

test('Sidebar places 总览/产物 directly below 新建线程, hides idle unpinned projects, differentiates git/folder leading icons, and pins projects or individual root chats', async () => {
  const onAddProject = vi.fn();
  await render(h(Sidebar, { boot, route: { name: 'home' }, onAddProject }));
  await tick(20);

  expect(get('.side-top.window-drag .traffic-space')).not.toBeNull();
  expect(get('.side-top .brand-id .brand-name').textContent).toBe('Hebi8/Orbit');
  expect(get('.side-top .brand-acts [aria-label="搜索"]')).not.toBeNull();
  expect(get('.side-top .brand-acts [aria-label="收起侧栏"]')).not.toBeNull();

  expect(all('.quick .qi').map((b) => b.textContent.replace('⌘N', '').trim())).toEqual(['新建线程', 'Hebi8', '管道']);
  // 总览 & 产物 sit at the very top of the scrollable container right below 新建线程.
  expect(get('.projects').firstElementChild.classList.contains('side-scroll-nav')).toBe(true);
  expect(all('.side-scroll-nav .qi').map((b) => b.textContent.trim())).toEqual(['总览', '产物']);
  expect(get('.sfoot [aria-label="设置"]')).not.toBeNull();
  expect(get('.sfoot [aria-label="设置"]').classList.contains('only-mobile')).toBe(false);

  expect(get('.projects > .slabel-row .slabel-link').textContent).toBe('项目与会话');
  const addBtn = get('.projects > .slabel-row [aria-label="添加项目"]');
  expect(addBtn).not.toBeNull();
  await click(addBtn);
  expect(onAddProject).toHaveBeenCalledTimes(1);

  // Idle unpinned projects stay hidden, and there is no "自由对话" group header—individual unbound chats render directly below projects.
  const visibleProjNames = () => all('.projects > .pgroup .ph .pn').map((el) => el.textContent);
  expect(visibleProjNames()).toEqual(['hebi8-Orbit', 'Tidal Atlas', 'Field Notes']);
  expect(host.textContent).not.toContain('自由对话');
  expect(all('.root-chats-list:not(.is-pinned-chats) .th .tt').map((el) => el.textContent)).toEqual(['衬线数字的选择']);

  // Leading icon slot distinguishes git vs plain-folder projects, while individual root chat rows expose Pin at the same leading column.
  expect(get('[aria-label="置顶 hebi8-Orbit"]').dataset.projKind).toBe('git');
  expect(get('[aria-label="置顶 Tidal Atlas"]').dataset.projKind).toBe('git');
  expect(get('[aria-label="置顶 Field Notes"]').dataset.projKind).toBe('folder');
  expect(get('[aria-label="置顶 衬线数字的选择"]')).not.toBeNull();

  // Clicking the leading icon slot pins Field Notes above unpinned projects; pinning an individual root chat floats that single session into the top pinned zone.
  await click('[aria-label="置顶 Field Notes"]');
  expect(visibleProjNames()).toEqual(['Field Notes', 'hebi8-Orbit', 'Tidal Atlas']);

  await act(async () => store.getState().setProjectPinned('weather', true));
  expect(visibleProjNames()).toEqual(['Field Notes', 'Weather Station', 'hebi8-Orbit', 'Tidal Atlas']);

  await click('[aria-label="置顶 衬线数字的选择"]');
  expect(all('.root-chats-list.is-pinned-chats .th .tt').map((el) => el.textContent)).toEqual(['衬线数字的选择']);
  expect(get('.root-chats-list:not(.is-pinned-chats)')).toBeNull();
});

test('NewThreadPage merges project and free chat without tabs and follows remembered project or unbound state', async () => {
  const create = vi.spyOn(api, 'createTask');
  store.getState().setLastNewEnv('atlas');
  composerDrafts.set('new-thread', { text: 'Check tidal harmonic drift', refIds: [] });

  await render(h(NewThreadPage, { boot }));
  expect(get('.nt-tabs')).toBeNull();
  expect(get('[aria-label="选择项目与目录"]').textContent).toContain('Tidal Atlas');

  // Switch environment directly to unbound free chat via the unified dropdown.
  await click('[aria-label="选择项目与目录"]');
  const unboundOpt = all('.nt-pop-item').find((el) => el.textContent.includes('自由对话 · 不绑定项目'));
  expect(unboundOpt).toBeTruthy();
  await click(unboundOpt);
  expect(store.getState().lastNewEnv).toBe('');
  expect(get('[aria-label="选择项目与目录"]').textContent).toContain('自由对话 · 不绑定项目');
  expect(get('.nt-wt-toggle')).toBeNull();

  await click('.send-icon-btn');
  await tick();
  expect(create).toHaveBeenCalledWith('_scratch', expect.objectContaining({ goal: 'Check tidal harmonic drift' }));
});

test('RightCard supports two-step inline topic unsubscribe and armed WakeGate cancellation, hidden when read-only or archived', async () => {
  const unsubSpy = vi.spyOn(api, 'unsubscribeBusTopic');
  const gateSpy = vi.spyOn(api, 'deleteBusGate');
  const tl = await api.getTaskTimeline('lunar');

  // 1. Read-only (displayOnly) and archived tasks hide inline cancel/unsubscribe controls.
  await render(h(RightCard, { tl, boot, displayOnly: true }));
  await tick(20);
  expect(host.textContent).toContain('daily:brief');
  expect(host.textContent).toContain('门 A · 缓存验收');
  expect(get('[aria-label="取消订阅 daily:brief"]')).toBeNull();
  expect(get('[aria-label="取消门闩 门 A · 缓存验收"]')).toBeNull();

  await render(h(RightCard, { tl: { ...tl, task: { ...tl.task, archivedAt: Date.now() } }, boot }));
  await tick(20);
  expect(get('[aria-label="取消订阅 daily:brief"]')).toBeNull();
  expect(get('[aria-label="取消门闩 门 A · 缓存验收"]')).toBeNull();

  // 2. Active writable session: two-step unsubscribe and two-step WakeGate cancel with mutually exclusive arming.
  await render(h(RightCard, { tl, boot }));
  await tick(20);

  await click('[aria-label="取消订阅 daily:brief"]');
  expect(unsubSpy).not.toHaveBeenCalled();
  expect(get('[aria-label="确认退订 daily:brief"]')).not.toBeNull();

  // Arming gate cancel disarms the subscription confirm button cleanly.
  await click('[aria-label="取消门闩 门 A · 缓存验收"]');
  expect(gateSpy).not.toHaveBeenCalled();
  expect(get('[aria-label="确认退订 daily:brief"]')).toBeNull();
  expect(get('[aria-label="确认取消门闩 门 A · 缓存验收"]')).not.toBeNull();

  // Confirm WakeGate cancellation calls deleteBusGate('gate-a') and removes the gate on refresh.
  await click('[aria-label="确认取消门闩 门 A · 缓存验收"]');
  await tick(30);
  expect(gateSpy).toHaveBeenCalledWith('gate-a');
  expect(host.textContent).not.toContain('门 A · 缓存验收');

  // Now arm and confirm topic unsubscribe -> calls unsubscribeBusTopic({ mailbox_id: 'task:lunar', topic_id: 'daily:brief' }) and removes row.
  await click('[aria-label="取消订阅 daily:brief"]');
  await click('[aria-label="确认退订 daily:brief"]');
  await tick(30);
  expect(unsubSpy).toHaveBeenCalledWith({ mailbox_id: 'task:lunar', topic_id: 'daily:brief' });
  expect(host.textContent).not.toContain('daily:brief');
});
