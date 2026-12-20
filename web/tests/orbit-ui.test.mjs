// @vitest-environment happy-dom
import { act, createElement, Fragment } from 'react';
import { createRoot } from 'react-dom/client';
import { onlineManager, QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { DeviceRoleIcon } from '../src/components/DeviceRoleIcon';
import { TrymentClock } from '../src/components/TrymentClock';
import { WorkbenchIcon } from '../src/components/WorkbenchIcon';
import { useCurfew } from '../src/hooks/useCurfew';
import { api } from '../src/lib/api';
import { composerDrafts } from '../src/lib/drafts';
import { defaultCurfew } from '../src/lib/orbit';
import { Composer } from '../src/session/Composer';
import { Segments } from '../src/session/Segments';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';
import { makeTask } from './support/sessionFixtures.ts';

let host, root, client;
beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date(2026, 11, 15, 23, 29, 59));
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  client = new QueryClient();
  store.setState({ curfewCutoff: defaultCurfew, curfewActive: false, previewPhase: null, wsStatus: 'live', hubLatency: 12 });
});

afterEach(async () => {
  await act(async () => root.unmount());
  client.clear();
  host.remove();
  localStorage.clear();
  vi.restoreAllMocks();
  vi.useRealTimers();
  onlineManager.setOnline(true);
});

test('the dial uses a fixed pointer, takes a rest, stops when hidden and catches up on wake', async () => {
  const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(false);
  await act(async () => root.render(createElement(TrymentClock)));
  const svg = host.querySelector('.tryment-stage');
  expect(svg.querySelectorAll('line')).toHaveLength(120);
  expect(svg.querySelectorAll('polygon')).toHaveLength(12);
  const [outer, inner] = svg.querySelectorAll('.tryment-ring');
  expect(outer.textContent).toBe('⊕ΩΨΧΦΥΤΣΡΠΟΞΝΜΛΚΙΘΗΖΕΔΓΒΑ');
  expect(inner.textContent).toBe('ⅫⅠⅡⅢⅣⅤⅥⅦⅧⅨⅩⅪ');
  expect(host.querySelector('.tryment-date').textContent).toContain('DecembeR 15, 2026');
  expect(host.querySelector('.tryment-date').textContent).not.toMatch(/\d+:\d+/);
  const angle = outer.style.transform;
  await act(async () => store.setState({ hubLatency: 900 }));
  expect(svg.querySelector('circle').getAttribute('stroke-dasharray')).toBe('4 6');
  await act(async () => store.setState({ previewPhase: 'umbra' }));
  await vi.advanceTimersByTimeAsync(5000);
  expect(outer.style.transform).toBe(angle);
  expect(host.textContent).toContain('UMBRA REST');
  await act(async () => store.setState({ previewPhase: null, hubLatency: 22 }));
  expect(outer.style.transform).not.toBe(angle);
  const resumed = outer.style.transform;
  hidden.mockReturnValue(true);
  document.dispatchEvent(new Event('visibilitychange'));
  await vi.advanceTimersByTimeAsync(5000);
  expect(outer.style.transform).toBe(resumed);
  hidden.mockReturnValue(false);
  document.dispatchEvent(new Event('visibilitychange'));
  expect(outer.style.transform).not.toBe(resumed);
});

test('automatic local cutoff removes input and actions, keeping the draft through next-day resume', async () => {
  const task = { taskId: 'draft-clock', projectId: '_scratch', preferredAdapter: 'agy', state: 'done' };
  const draft = { text: 'Keep this draft', refIds: [] };
  composerDrafts.set(task.taskId, draft);
  store.getState().setCurfewCutoff({ ...defaultCurfew, enabled: true });
  const actions = { onEditDone: vi.fn(), members: [], editing: null };
  function Surface() {
    useCurfew();
    return createElement(Fragment, null,
      createElement(Composer, { task, ...actions }),
      createElement(Composer, { task: { ...task, taskId: 'child' }, inDrawer: true, ...actions }));
  }
  await act(async () => root.render(createElement(QueryClientProvider, { client }, createElement(Surface))));
  expect(host.querySelector('textarea').value).toBe(draft.text);
  expect(host.querySelectorAll('.send-icon-btn')[1].disabled).toBe(true);
  await act(async () => vi.advanceTimersByTimeAsync(1000));
  expect(host.querySelectorAll('.rest-rail')).toHaveLength(2);
  expect(host.querySelector('textarea, .send-icon-btn')).toBeNull();
  vi.setSystemTime(new Date(2026, 11, 16, 7, 30));
  await act(async () => window.dispatchEvent(new Event('pageshow')));
  expect(host.querySelector('textarea').value).toBe(draft.text);
  expect(host.querySelectorAll('.send-icon-btn')).toHaveLength(2);
  composerDrafts.clear(task.taskId);
});

test('an offline mutation rechecks local time at dispatch, even if the hidden tab has not rendered rest', async () => {
  const http = vi.spyOn(globalThis, 'fetch').mockResolvedValue(new Response('{}'));
  store.getState().setCurfewCutoff({ ...defaultCurfew, enabled: true });
  onlineManager.setOnline(false);
  const deferred = client.getMutationCache().build(client, {
    mutationFn: () => api.followup('lunar', { message: 'Continue' }),
  });
  const result = expect(deferred.execute()).rejects.toMatchObject({ code: 'CURFEW_ACTIVE' });
  await vi.advanceTimersByTimeAsync(1000);
  expect(deferred.state.isPaused).toBe(true);
  onlineManager.setOnline(true);
  await client.resumePausedMutations();
  await result;
  await expect(api.postBoardMessage('lunar', { body: 'Review' })).rejects.toMatchObject({ code: 'CURFEW_ACTIVE' });
  await expect(api.createTask('orbit', { goal: 'New' })).rejects.toMatchObject({ code: 'CURFEW_ACTIVE' });
  expect(http).not.toHaveBeenCalled();
  await api.getTaskTimeline('lunar');
  expect(http).toHaveBeenCalledExactlyOnceWith('/api/tasks/lunar/timeline?includeRaw=0', expect.anything());
});

test('one disclosure keeps intermediate updates readable and the final reply visible', async () => {
  const segs = [
    { kind: 'work', key: 'a', startedAt: 0, endedAt: 100, items: [{ kind: 'thought', key: 't', text: 'Plan' }] },
    { kind: 'msg', key: 'b', text: 'First paragraph' },
    { kind: 'work', key: 'c', startedAt: 300, endedAt: 400, items: [
      { kind: 'tool', key: 't2', step: { id: 'tool', verb: '运行', title: 'Run checks', status: 'completed' } },
    ] },
    { kind: 'msg', key: 'd', text: 'Last paragraph' },
  ];
  await act(async () => root.render(createElement(Segments, { segs })));
  expect(host.querySelectorAll('.proc-summary')).toHaveLength(1);
  expect(host.querySelector('.proc-summary').textContent).toContain('过程 · 思考与 1 步调用');
  expect(host.querySelector('.proc-details').textContent).not.toContain('paragraph');
  expect([...host.querySelectorAll('p')].map((p) => p.textContent)).toEqual(['Last paragraph']);
  await act(async () => host.querySelector('.proc-summary').click());
  expect(host.querySelector('.proc-body').textContent).toContain('Run checks');
  expect(host.querySelector('.proc-body').textContent).toContain('First paragraph');
  expect(host.querySelector('.proc-body').textContent).not.toContain('Last paragraph');
  expect(host.querySelector('.turn-answer').textContent).toContain('Last paragraph');
});

test('orbital phase glyphs encode machine role, folders and archive actions without object icons', async () => {
  const base = { status: 'online', transportMode: 'ws', os: 'darwin' };
  await act(async () => root.render(createElement(Fragment, null,
    createElement(DeviceRoleIcon, { machine: { ...base, machineId: 'duty', role: 'full' }, isActiveDuty: true, isCurrentDevice: true }),
    createElement(DeviceRoleIcon, { machine: { ...base, machineId: 'peer', role: 'full' } }),
    createElement(DeviceRoleIcon, { machine: { ...base, machineId: 'worker', role: 'worker' } }),
    createElement(WorkbenchIcon, { name: 'Folder', size: 13 }),
    createElement(WorkbenchIcon, { name: 'Archive', size: 13 }),
  )));
  const glyphs = host.querySelectorAll('svg.phase-glyph');
  expect(glyphs).toHaveLength(5);
  expect(glyphs[0].querySelectorAll('circle')).toHaveLength(2);
  expect(glyphs[1].querySelectorAll('circle')).toHaveLength(1);
  expect(glyphs[2].querySelector('circle').getAttribute('stroke-dasharray')).toBe('1.1 3.18');
  expect(glyphs[3].querySelector('path').getAttribute('d')).toBe('M2 5v10M6 7h12M6 13h8');
  expect(glyphs[4].querySelectorAll('path')).toHaveLength(2);
});

test('an empty composer context meter keeps the 14px ring and a dash', async () => {
  const task = makeTask({ taskId: 'lunar', projectId: 'orbit', title: 'Session', goal: 'Goal',
    requiredCapability: 'code', state: 'in_review', updatedAt: 2000 });
  await act(async () => root.render(createElement(QueryClientProvider, { client },
    createElement(Composer, { task, members: [], editing: null, onEditDone: () => {}, contextUsage: null }))));
  const meter = host.querySelector('.tel-btn');
  expect(meter?.getAttribute('data-tel-mode')).toBe('context');
  expect(meter?.querySelector('svg')?.getAttribute('viewBox')).toBe('0 0 14 14');
  expect(meter?.textContent).toBe('—');
});
