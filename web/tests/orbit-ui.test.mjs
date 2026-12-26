// @vitest-environment happy-dom
import { act, createElement, Fragment } from 'react';
import { createRoot } from 'react-dom/client';
import { onlineManager, QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { DeviceRoleIcon } from '../src/components/DeviceRoleIcon';
import { HtmlSurfaceSelectionBar, HtmlSurfaceStage } from '../src/components/HtmlSurface';
import { Md } from '../src/components/Md';
import { TrymentClock } from '../src/components/TrymentClock';
import { WorkbenchIcon } from '../src/components/WorkbenchIcon';
import { WorkspaceReady } from '../src/hooks/queries';
import { useCurfew } from '../src/hooks/useCurfew';
import { api } from '../src/lib/api';
import { attemptWatchRegistry } from '../src/lib/attemptStream';
import { composerDrafts } from '../src/lib/drafts';
import {
  SURFACE_CSP_CONTENT,
  SURFACE_MAX_ENTRIES,
  htmlSurfaceStore,
  makeSurfaceKey,
  parseOrbitHtmlInfo,
  parseSurfaceGuestMessage,
  scanOrbitHtmlFences,
} from '../src/lib/htmlSurface';
import { defaultCurfew } from '../src/lib/orbit';
import { parseHash, paths } from '../src/lib/router';
import { SurfaceWindowPage } from '../src/pages/SurfaceWindowPage';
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
  sessionStorage.clear();
  htmlSurfaceStore.resetForTests();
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
  const actions = { onEditDone: vi.fn(), editing: null };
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
    createElement(Composer, { task, editing: null, onEditDone: () => {}, contextUsage: null }))));
  const meter = host.querySelector('.tel-btn');
  expect(meter?.getAttribute('data-tel-mode')).toBe('context');
  expect(meter?.querySelector('svg')?.getAttribute('viewBox')).toBe('0 0 14 14');
  expect(meter?.textContent).toBe('—');
});

test('orbit-html streaming closure guard holds placeholder until closed while ordinary html stays <pre>', async () => {
  const unclosedMd = [
    '```html',
    '<div class="plain">static snippet</div>',
    '```',
    '',
    '```orbit-html title="Live Canvas" height=240',
    '<div id="app">streaming...</div>',
  ].join('\n');

  const segsStreaming = [
    { kind: 'msg', key: 'm1', targetId: 'evt-stream-1', text: unclosedMd },
  ];
  await act(async () => root.render(createElement(Segments, { segs: segsStreaming, taskId: 'tsk-surf', live: true })));

  // Ordinary html stays a regular code block, and unclosed orbit-html renders placeholder with ZERO iframes.
  expect(host.querySelectorAll('pre.md-code-pre')).toHaveLength(1);
  expect(host.querySelector('pre.md-code-pre')?.textContent).toContain('static snippet');
  expect(host.querySelectorAll('iframe')).toHaveLength(0);
  const ph = host.querySelector('.html-surface-placeholder');
  expect(ph?.getAttribute('data-surface-state')).toBe('streaming');
  expect(ph?.textContent).toContain('正在生成交互画布 · Live Canvas');

  // Once the closing fence arrives, the sandboxed iframe mounts.
  const closedMd = `${unclosedMd}\n\`\`\``;
  const segsClosed = [
    { kind: 'msg', key: 'm1', targetId: 'evt-stream-1', text: closedMd },
  ];
  await act(async () => root.render(createElement(Segments, { segs: segsClosed, taskId: 'tsk-surf', live: true })));
  expect(host.querySelector('.html-surface-placeholder')).toBeNull();
  expect(host.querySelectorAll('iframe.html-surface-iframe')).toHaveLength(1);

  // Standalone <Md> without assistant surfaceContext (e.g. FilePreviewModal / board) never mounts an iframe.
  await act(async () => root.render(createElement(Md, { text: closedMd })));
  expect(host.querySelectorAll('iframe')).toHaveLength(0);
  expect(host.querySelectorAll('pre.md-code-pre')).toHaveLength(2);
});

test('orbit-html srcdoc enforces strict leading CSP, sandbox="allow-scripts", and live theme updates without reload', async () => {
  const md = [
    '```orbit-html id="csp-check" title="CSP Check" height=280',
    '<!doctype html><html><head><base href="https://evil.example/"><title>User</title></head><body><button>Click</button></body></html>',
    '```',
  ].join('\n');

  await act(async () => root.render(createElement(Segments, {
    segs: [{ kind: 'msg', key: 'm-csp', targetId: 'evt-csp', text: md }],
    taskId: 'tsk-csp',
    live: false,
  })));

  const iframe = host.querySelector('iframe.html-surface-iframe');
  expect(iframe).not.toBeNull();
  expect(iframe.getAttribute('sandbox')).toBe('allow-scripts');
  expect(iframe.getAttribute('sandbox')).not.toContain('allow-same-origin');
  expect(iframe.getAttribute('sandbox')).not.toContain('allow-popups');
  expect(iframe.getAttribute('sandbox')).not.toContain('allow-forms');
  expect(iframe.getAttribute('referrerpolicy')).toBe('no-referrer');

  const srcDoc = iframe.getAttribute('srcdoc') ?? '';
  const cspIdx = srcDoc.indexOf(`<meta http-equiv="Content-Security-Policy" content="${SURFACE_CSP_CONTENT}">`);
  const userTitleIdx = srcDoc.indexOf('<title>User</title>');
  expect(cspIdx).toBeGreaterThan(-1);
  expect(userTitleIdx).toBeGreaterThan(cspIdx);
  expect(srcDoc).toContain("connect-src 'none'");
  expect(srcDoc).toContain("form-action 'none'");
  expect(srcDoc).toContain("base-uri 'none'");
  expect(srcDoc).not.toContain('https://evil.example/');

  // Toggling host theme posts orbit-surface:theme without mutating srcDoc (no reload).
  const fakeWin = { postMessage: vi.fn() };
  Object.defineProperty(iframe, 'contentWindow', { value: fakeWin, configurable: true });
  await act(async () => store.getState().toggleTheme());
  expect(iframe.getAttribute('srcdoc')).toBe(srcDoc);
  expect(fakeWin.postMessage).toHaveBeenCalledWith(
    expect.objectContaining({ type: 'orbit-surface:theme', mode: store.getState().theme }),
    '*',
  );
  // Restore dark mode for subsequent tests.
  if (store.getState().theme !== 'dark') {
    await act(async () => store.getState().toggleTheme());
  }
});

test('unnamed surfaces isolate state across messages while named id revisions carry state and advance right stage', async () => {
  // 1. Unnamed blocks across two different messages must never leak state.
  const unnamedMd = '```orbit-html title="Counter"\n<div>v1</div>\n```';
  const segsUnnamed = [
    { kind: 'msg', key: 'm-a', targetId: 'msg-a', text: unnamedMd },
    { kind: 'msg', key: 'm-b', targetId: 'msg-b', text: unnamedMd },
  ];
  await act(async () => root.render(createElement(Fragment, null,
    createElement(Segments, { segs: [segsUnnamed[0]], taskId: 'tsk-iso' }),
    createElement(Segments, { segs: [segsUnnamed[1]], taskId: 'tsk-iso' }),
  )));
  const keyA = makeSurfaceKey('tsk-iso', 'msg-a', 'blk-0');
  const keyB = makeSurfaceKey('tsk-iso', 'msg-b', 'blk-0');
  htmlSurfaceStore.setState(keyA, { count: 9 });
  expect(htmlSurfaceStore.getState(keyA)).toEqual({ count: 9 });
  expect(htmlSurfaceStore.getState(keyB)).toBeNull();

  // 2. Named surface `id="pricing-sim"` switches top -> right (collapsing inline into anchor pill),
  //    preserves live state across Preview/Source toggles, seeds state into newer revisions,
  //    and resists historical backfill regression.
  const namedV1 = '```orbit-html id="pricing-sim" title="Pricing v1"\n<div>v1</div>\n```';
  const namedV2 = '```orbit-html id="pricing-sim" title="Pricing v2"\n<div>v2</div>\n```';
  function SplitHarness({ includeV1 = true, includeV2 = false }) {
    const rightKey = htmlSurfaceStore.getSnapshot().rightStageByTask['tsk-named'] ?? null;
    return createElement(Fragment, null,
      includeV1 ? createElement(Segments, {
        segs: [{ kind: 'msg', key: 'm10', targetId: 'msg-v1', text: namedV1 }],
        taskId: 'tsk-named',
      }) : null,
      includeV2 ? createElement(Segments, {
        segs: [{ kind: 'msg', key: 'm20', targetId: 'msg-v2', text: namedV2 }],
        taskId: 'tsk-named',
      }) : null,
      rightKey ? createElement(HtmlSurfaceStage, {
        taskId: 'tsk-named',
        surfaceKey: rightKey,
        onClose: () => htmlSurfaceStore.dismissRightStage('tsk-named', rightKey),
      }) : null,
    );
  }
  await act(async () => root.render(createElement(SplitHarness, { includeV1: true, includeV2: false })));
  const v1Key = makeSurfaceKey('tsk-named', 'msg-v1', 'pricing-sim');
  htmlSurfaceStore.setState(v1Key, { seats: 12 });

  // Preview -> Source -> Preview toggle MUST rehydrate iframe srcDoc with latest saved state (not stale null).
  const sourceBtn = [...host.querySelectorAll('button')].find((b) => b.textContent?.includes('源码'));
  await act(async () => sourceBtn.click());
  expect(host.querySelectorAll('iframe.html-surface-iframe')).toHaveLength(0);
  const previewBtn = [...host.querySelectorAll('button')].find((b) => b.textContent?.includes('预览'));
  await act(async () => previewBtn.click());
  expect(host.querySelector('iframe.html-surface-iframe')?.getAttribute('srcdoc')).toContain('{"seats":12}');

  // Mounting a newer inline revision directly MUST inherit {"seats":12} inside its iframe srcDoc on first mount.
  await act(async () => root.render(createElement(Segments, {
    segs: [{ kind: 'msg', key: 'm15', targetId: 'msg-v15', text: '```orbit-html id="pricing-sim" title="Pricing v1.5"\n<div>v15</div>\n```' }],
    taskId: 'tsk-named',
  })));
  expect(host.querySelector('iframe.html-surface-iframe')?.getAttribute('srcdoc')).toContain('{"seats":12}');

  // Switch top -> right via header button.
  await act(async () => root.render(createElement(SplitHarness, { includeV1: true, includeV2: false })));
  const openRightBtn = [...host.querySelectorAll('button')].find((b) => b.textContent?.includes('右侧交互'));
  expect(openRightBtn).toBeTruthy();
  await act(async () => openRightBtn.click());
  await act(async () => root.render(createElement(SplitHarness, { includeV1: true, includeV2: false })));

  // Inline slot collapses to compact anchor pill and exactly ONE live iframe runs in right stage.
  expect(host.querySelector('.html-surface-anchor')?.textContent).toContain('正在右侧交互 · Pricing v1');
  expect(host.querySelectorAll('iframe.html-surface-iframe')).toHaveLength(1);
  expect(host.querySelector('.html-surface-stage')?.getAttribute('data-surface-stage-key')).toBe(v1Key);

  // Newer turn emits `id="pricing-sim"`: seeds initial state and smoothly advances active right stage.
  await act(async () => root.render(createElement(SplitHarness, { includeV1: true, includeV2: true })));
  const v2Key = makeSurfaceKey('tsk-named', 'msg-v2', 'pricing-sim');
  expect(htmlSurfaceStore.getState(v2Key)).toEqual({ seats: 12 });
  expect(htmlSurfaceStore.getSnapshot().rightStageByTask['tsk-named']).toBe(v2Key);
  await act(async () => root.render(createElement(SplitHarness, { includeV1: true, includeV2: true })));
  expect(host.querySelector('.html-surface-stage')?.getAttribute('data-surface-stage-key')).toBe(v2Key);
  expect(host.querySelector('.html-surface-stage-ttl')?.textContent).toBe('Pricing v2');
  expect(host.querySelector('.html-surface-stage iframe')?.getAttribute('srcdoc')).toContain('{"seats":12}');

  // Late historical backfill (older seq=5) MUST NOT regress active right stage back from v2 (seq=20).
  await act(async () => root.render(createElement(Fragment, null,
    createElement(Segments, {
      segs: [{ kind: 'msg', key: 'm5', targetId: 'msg-v0', text: '```orbit-html id="pricing-sim" title="Pricing v0"\n<div>v0</div>\n```' }],
      taskId: 'tsk-named',
    }),
    createElement(SplitHarness, { includeV1: false, includeV2: true }),
  )));
  expect(htmlSurfaceStore.getSnapshot().rightStageByTask['tsk-named']).toBe(v2Key);
  expect(host.querySelector('.html-surface-stage-ttl')?.textContent).toBe('Pricing v2');
});

test('6-gate auto-open blocks replay, occupied right dock, busy composer, and dismissed surfaces while opening eligible live arrivals', async () => {
  const prevWidth = window.innerWidth;
  Object.defineProperty(window, 'innerWidth', { value: 1280, configurable: true });
  try {
    let gateState = { isForeground: true, atBottom: true, composerBusy: false };
    const unreg = htmlSurfaceStore.registerForegroundGate('tsk-gate', () => gateState);

    const rightMd = (id) => `\`\`\`orbit-html id="${id}" title="Panel ${id}" slot="right"\n<div>${id}</div>\n\`\`\``;

    // Gate 2: Replay / historical event (NOT stamped as live) must NOT auto-open.
    await act(async () => root.render(createElement(Segments, {
      segs: [{ kind: 'msg', key: 'g-replay', targetId: 'evt-replay', text: rightMd('replay-sim') }],
      taskId: 'tsk-gate',
    })));
    expect(htmlSurfaceStore.getSnapshot().rightStageByTask['tsk-gate']).toBeUndefined();

    // Gate 4: Live event while right dock is occupied (e.g. ChildSessionDrawer / Hebi8 inspector) must NOT auto-open.
    htmlSurfaceStore.setRightSlotOccupied('tsk-gate', true);
    htmlSurfaceStore.markLiveEventId('evt-occupied', 'tsk-gate');
    await act(async () => root.render(createElement(Segments, {
      segs: [{ kind: 'msg', key: 'g-occ', targetId: 'evt-occupied', text: rightMd('occ-sim') }],
      taskId: 'tsk-gate',
    })));
    expect(htmlSurfaceStore.getSnapshot().rightStageByTask['tsk-gate']).toBeUndefined();
    // Clearing occupation afterwards must NOT trigger a queued delayed popup.
    htmlSurfaceStore.setRightSlotOccupied('tsk-gate', false);
    expect(htmlSurfaceStore.getSnapshot().rightStageByTask['tsk-gate']).toBeUndefined();

    // Gate 3: Live event while user is actively typing in Composer must NOT auto-open.
    gateState = { isForeground: true, atBottom: true, composerBusy: true };
    htmlSurfaceStore.markLiveEventId('evt-busy', 'tsk-gate');
    await act(async () => root.render(createElement(Segments, {
      segs: [{ kind: 'msg', key: 'g-busy', targetId: 'evt-busy', text: rightMd('busy-sim') }],
      taskId: 'tsk-gate',
    })));
    expect(htmlSurfaceStore.getSnapshot().rightStageByTask['tsk-gate']).toBeUndefined();

    // Plain live bus_say that later gets a slot="right" fence added via editOf MUST NOT auto-open.
    gateState = { isForeground: true, atBottom: true, composerBusy: false };
    htmlSurfaceStore.markLiveEventId('evt-plain-edit', 'tsk-gate');
    await act(async () => root.render(createElement(Segments, {
      segs: [{ kind: 'busReply', key: 'br-plain', eventId: 'evt-plain-edit', seq: 10, createdAt: 1000, text: 'Working...' }],
      taskId: 'tsk-gate',
    })));
    await act(async () => root.render(createElement(Segments, {
      segs: [{ kind: 'busReply', key: 'br-plain', eventId: 'evt-plain-edit', seq: 10, createdAt: 1000, editedAt: 1500, text: rightMd('edit-added') }],
      taskId: 'tsk-gate',
    })));
    expect(htmlSurfaceStore.getSnapshot().rightStageByTask['tsk-gate']).toBeUndefined();

    // Leaving a session mid-stream clears live eligibility so returning to cached/completed data never auto-opens.
    htmlSurfaceStore.markLiveEventId('evt-left-midstream', 'tsk-gate');
    unreg();
    const unregReturned = htmlSurfaceStore.registerForegroundGate('tsk-gate', () => gateState);
    await act(async () => root.render(createElement(Segments, {
      segs: [{ kind: 'msg', key: 'g-left', targetId: 'evt-left-midstream', text: rightMd('left-sim') }],
      taskId: 'tsk-gate',
    })));
    expect(htmlSurfaceStore.getSnapshot().rightStageByTask['tsk-gate']).toBeUndefined();

    // All 6 gates satisfied: live arrival opens right stage cleanly.
    htmlSurfaceStore.markLiveEventId('evt-live-ok', 'tsk-gate');
    await act(async () => root.render(createElement(Segments, {
      segs: [{ kind: 'msg', key: 'g-ok', targetId: 'evt-live-ok', text: rightMd('live-sim') }],
      taskId: 'tsk-gate',
    })));
    const okKey = makeSurfaceKey('tsk-gate', 'evt-live-ok', 'live-sim');
    expect(htmlSurfaceStore.getSnapshot().rightStageByTask['tsk-gate']).toBe(okKey);

    // Gate 6 + bus_say editOf: dismissing with × prevents re-opening even when the message edits in place.
    htmlSurfaceStore.dismissRightStage('tsk-gate', okKey);
    expect(htmlSurfaceStore.getSnapshot().rightStageByTask['tsk-gate']).toBeUndefined();
    await act(async () => root.render(createElement(Segments, {
      segs: [{ kind: 'busReply', key: 'br-evt-live-ok', eventId: 'evt-live-ok', seq: 2, createdAt: 1000, editedAt: 2000, text: rightMd('live-sim') + '\nupdated' }],
      taskId: 'tsk-gate',
    })));
    expect(htmlSurfaceStore.getSnapshot().rightStageByTask['tsk-gate']).toBeUndefined();
    // Say bubble keeps compact launcher rather than forcing an inline iframe inside narrow bubble geometry.
    expect(host.querySelector('.html-surface-launcher.is-bubble')).not.toBeNull();
    expect(host.querySelectorAll('iframe')).toHaveLength(0);

    unregReturned();
  } finally {
    Object.defineProperty(window, 'innerWidth', { value: prevWidth, configurable: true });
  }
});

test('orbit-surface:selection surfaces [带入对话] without stealing focus and appends draft on click', async () => {
  const task = makeTask({
    taskId: 'tsk-sel',
    projectId: 'orbit',
    title: 'Selection Handoff',
    goal: 'Goal',
    requiredCapability: 'code',
    state: 'in_review',
    updatedAt: 2000,
  });
  composerDrafts.clear(task.taskId);
  const md = '```orbit-html id="picker" title="Parameter Picker"\n<div>picker</div>\n```';

  await act(async () => root.render(createElement(QueryClientProvider, { client },
    createElement(Fragment, null,
      createElement('button', { type: 'button', id: 'outside-focus' }, 'Other'),
      createElement(Segments, {
        segs: [{ kind: 'msg', key: 'msel', targetId: 'evt-sel', text: md }],
        taskId: task.taskId,
      }),
      createElement(Composer, {
        task,
        editing: null,
        onEditDone: () => {},
        topSlot: (appendDraft) => createElement(HtmlSurfaceSelectionBar, { taskId: task.taskId, appendDraft }),
      }),
    ),
  )));

  const outsideBtn = host.querySelector('#outside-focus');
  outsideBtn.focus();
  expect(document.activeElement).toBe(outsideBtn);

  const iframe = host.querySelector('iframe.html-surface-iframe');
  const fakeWin = { postMessage: vi.fn() };
  Object.defineProperty(iframe, 'contentWindow', { value: fakeWin, configurable: true });

  // Spoofed message from a different source MUST be ignored.
  await act(async () => {
    window.dispatchEvent(new MessageEvent('message', {
      source: window,
      data: { type: 'orbit-surface:selection', label: 'Spoof', text: 'Should be ignored' },
    }));
  });
  expect(host.querySelector('.html-surface-sel-bar')).toBeNull();

  // Oversized full payload (> 16 KB UTF-8 bytes combining CJK text + state) MUST be rejected.
  const oversizedSelection = {
    type: 'orbit-surface:selection',
    label: 'Oversized',
    text: '中'.repeat(3500),
    state: { blob: 'x'.repeat(10000) },
  };
  expect(parseSurfaceGuestMessage(oversizedSelection)).toBeNull();
  await act(async () => {
    window.dispatchEvent(new MessageEvent('message', {
      source: fakeWin,
      data: oversizedSelection,
    }));
  });
  expect(host.querySelector('.html-surface-sel-bar')).toBeNull();

  // Authentic message from iframe.contentWindow renders the bar WITHOUT stealing focus.
  await act(async () => {
    window.dispatchEvent(new MessageEvent('message', {
      source: fakeWin,
      data: {
        type: 'orbit-surface:selection',
        label: 'Plan B · 4 workers',
        text: 'Use Plan B with 4 workers and 256MB cache.',
        state: { plan: 'B', workers: 4 },
      },
    }));
  });
  const selBar = host.querySelector('.html-surface-sel-bar');
  expect(selBar).not.toBeNull();
  expect(selBar.textContent).toContain('Parameter Picker');
  expect(selBar.textContent).toContain('Plan B · 4 workers');
  expect(document.activeElement).toBe(outsideBtn);

  // Clicking [带入对话] appends text to Composer draft and dismisses the bar.
  const applyBtn = host.querySelector('.html-surface-sel-apply');
  await act(async () => applyBtn.click());
  expect(host.querySelector('.html-surface-sel-bar')).toBeNull();
  expect(host.querySelector('textarea').value).toBe('Use Plan B with 4 workers and 256MB cache.');
  expect(htmlSurfaceStore.getState(makeSurfaceKey(task.taskId, 'evt-sel', 'picker'))).toEqual({ plan: 'B', workers: 4 });
  composerDrafts.clear(task.taskId);
});

test('surface route helper and fence info parser handle encoded refs and shorthand attributes', () => {
  expect(parseOrbitHtmlInfo('id="sim-1" title="My Sim" right height=999', 0)).toEqual({
    explicitId: 'sim-1',
    blockId: 'sim-1',
    title: 'My Sim',
    slot: 'right',
    height: 640,
  });
  expect(parseOrbitHtmlInfo('height=40', 2)).toEqual({
    blockId: 'blk-2',
    title: 'HTML 画布',
    slot: 'top',
    height: 120,
  });
  const fences = scanOrbitHtmlFences([
    '````markdown',
    '```orbit-html title="Nested Example"',
    '<div>ignored</div>',
    '```',
    '````',
    '```orbit-html id="real"',
    '<div>real</div>',
    '```',
  ].join('\n'));
  expect(fences).toHaveLength(1);
  expect(fences[0].meta.blockId).toBe('real');
  expect(fences[0].closed).toBe(true);

  const surfaceHash = paths.surface('lunar', 'evt-12:budget-sim');
  expect(surfaceHash).toBe('#/surface/lunar/evt-12%3Abudget-sim');
  expect(parseHash(surfaceHash)).toEqual({
    name: 'surface',
    taskId: 'lunar',
    surfaceRef: 'evt-12:budget-sim',
  });
});

test('BroadcastChannel synchronizes cross-window state, selections, and slot transfers from pop-out back to right stage', () => {
  const peers = new Set();
  class FakeBroadcastChannel {
    constructor(name) {
      this.name = name;
      this.onmessage = null;
      peers.add(this);
    }
    postMessage(data) {
      for (const peer of peers) {
        if (peer !== this && peer.name === this.name && typeof peer.onmessage === 'function') {
          peer.onmessage({ data });
        }
      }
    }
    close() {
      peers.delete(this);
    }
  }
  const origBC = globalThis.BroadcastChannel;
  globalThis.BroadcastChannel = FakeBroadcastChannel;
  try {
    htmlSurfaceStore.resetForTests();
    const rec = htmlSurfaceStore.registerSurface({
      taskId: 'tsk-bc',
      rootMessageId: 'evt-bc',
      blockId: 'budget',
      explicitId: 'budget',
      title: 'Budget Canvas',
      preferredSlot: 'top',
      code: '<div>budget</div>',
    });

    const remote = new FakeBroadcastChannel('orbit.html-surface.v1');

    // Cross-workspace preview packets MUST be ignored and never pollute real sessionStorage.
    remote.postMessage({
      senderId: 'preview-tab',
      workspaceScope: 'preview.surface',
      kind: 'code-update',
      record: {
        ...rec,
        surfaceKey: 'preview.surface:tsk-bc:evt-bc:budget',
        title: 'Preview Polluter',
      },
    });
    expect(htmlSurfaceStore.getRecord('preview.surface:tsk-bc:evt-bc:budget')).toBeUndefined();
    expect(sessionStorage.getItem('orbit.htmlSurface.v1') ?? '').not.toContain('Preview Polluter');

    remote.postMessage({
      senderId: 'remote-popout',
      workspaceScope: 'surface',
      kind: 'window-opened',
      taskId: 'tsk-bc',
      surfaceKey: rec.surfaceKey,
    });
    expect(htmlSurfaceStore.getSnapshot().windowOpenKeys[rec.surfaceKey]).toBe(true);

    remote.postMessage({
      senderId: 'remote-popout',
      workspaceScope: 'surface',
      kind: 'selection-update',
      taskId: 'tsk-bc',
      selection: {
        taskId: 'tsk-bc',
        surfaceKey: rec.surfaceKey,
        title: 'Budget Canvas',
        label: 'Tier 2',
        text: 'Select Tier 2 budget profile.',
        updatedAt: Date.now(),
      },
    });
    expect(htmlSurfaceStore.getSnapshot().selectionByTask['tsk-bc']?.label).toBe('Tier 2');

    remote.postMessage({
      senderId: 'remote-popout',
      workspaceScope: 'surface',
      kind: 'slot-transfer',
      taskId: 'tsk-bc',
      surfaceKey: rec.surfaceKey,
      targetSlot: 'right',
      state: { tier: 2 },
      hasState: true,
    });
    expect(htmlSurfaceStore.getSnapshot().windowOpenKeys[rec.surfaceKey]).toBeUndefined();
    expect(htmlSurfaceStore.getSnapshot().rightStageByTask['tsk-bc']).toBe(rec.surfaceKey);
    expect(htmlSurfaceStore.getState(rec.surfaceKey)).toEqual({ tier: 2 });
    remote.close();
  } finally {
    htmlSurfaceStore.resetForTests();
    globalThis.BroadcastChannel = origBC;
  }
});

test('LRU eviction stays <= 64 across 70+ tasks, keeps active inline preview mounted, and re-registers evicted blocks on right-stage click', async () => {
  const inlineMd = '```orbit-html id="kept-inline" title="Inline Kept"\n<div>inline-live</div>\n```';
  function InlineAndStageHarness() {
    const rightKey = htmlSurfaceStore.getSnapshot().rightStageByTask['tsk-inline'] ?? null;
    return createElement(Fragment, null,
      createElement(Segments, {
        segs: [{ kind: 'msg', key: 'm1', targetId: 'evt-inline', text: inlineMd }],
        taskId: 'tsk-inline',
      }),
      rightKey ? createElement(HtmlSurfaceStage, {
        taskId: 'tsk-inline',
        surfaceKey: rightKey,
        onClose: () => htmlSurfaceStore.dismissRightStage('tsk-inline', rightKey),
      }) : null,
    );
  }
  await act(async () => root.render(createElement(InlineAndStageHarness)));
  expect(host.querySelectorAll('iframe.html-surface-iframe')).toHaveLength(1);
  const inlineKey = makeSurfaceKey('tsk-inline', 'evt-inline', 'kept-inline');

  // Register and open right stages across 72 distinct background tasks.
  for (let i = 1; i <= 72; i++) {
    const tid = `tsk-bg-${i}`;
    const rec = htmlSurfaceStore.registerSurface({
      taskId: tid,
      rootMessageId: `evt-bg-${i}`,
      blockId: `blk-${i}`,
      title: `BG ${i}`,
      preferredSlot: 'top',
      code: `<div>bg-${i}</div>`,
    });
    htmlSurfaceStore.setState(rec.surfaceKey, { idx: i });
    htmlSurfaceStore.openInRightStage(tid, rec.surfaceKey, { manual: true });
  }

  const snapAfterFlood = htmlSurfaceStore.getSnapshot();
  expect(Object.keys(snapAfterFlood.records).length).toBeLessThanOrEqual(SURFACE_MAX_ENTRIES);
  expect(Object.keys(snapAfterFlood.states).length).toBeLessThanOrEqual(SURFACE_MAX_ENTRIES);
  expect(htmlSurfaceStore.getRecord(inlineKey)).toBeUndefined();

  // Active inline `top` preview MUST remain mounted even after its record was evicted from LRU.
  await act(async () => root.render(createElement(InlineAndStageHarness)));
  expect(host.querySelectorAll('iframe.html-surface-iframe')).toHaveLength(1);

  // Clicking `右侧交互` on the evicted inline block re-registers it on demand and opens right stage immediately.
  const openRightBtn = [...host.querySelectorAll('button')].find((b) => b.textContent?.includes('右侧交互'));
  expect(openRightBtn).toBeTruthy();
  await act(async () => openRightBtn.click());
  await act(async () => root.render(createElement(InlineAndStageHarness)));
  expect(host.querySelector('.html-surface-stage')?.getAttribute('data-surface-stage-key')).toBe(inlineKey);
  expect(host.querySelectorAll('.html-surface-stage iframe.html-surface-iframe')).toHaveLength(1);
  expect(host.querySelector('.html-surface-stage')?.textContent).not.toContain('等待画布内容就绪');

  // Active foreground pinned right-stage record survives 70 more registrations in other tasks.
  const unregFg = htmlSurfaceStore.registerForegroundGate('tsk-inline', () => ({
    isForeground: true,
    atBottom: true,
    composerBusy: false,
  }));
  htmlSurfaceStore.setState(inlineKey, { keep: true });
  for (let i = 1; i <= 70; i++) {
    htmlSurfaceStore.registerSurface({
      taskId: `tsk-flood-${i}`,
      rootMessageId: `evt-f-${i}`,
      blockId: `blk-f-${i}`,
      title: `Flood ${i}`,
      preferredSlot: 'top',
      code: `<div>flood-${i}</div>`,
    });
  }
  expect(htmlSurfaceStore.getRecord(inlineKey)?.title).toBe('Inline Kept');
  expect(htmlSurfaceStore.getState(inlineKey)).toEqual({ keep: true });
  expect(Object.keys(htmlSurfaceStore.getSnapshot().records).length).toBeLessThanOrEqual(SURFACE_MAX_ENTRIES);
  unregFg();
});

test('SurfaceWindowPage enforces incomplete-page guard (>500 events), hides folded commentary, and watches live attempts via watch_attempts', async () => {
  vi.useRealTimers();
  const boot = { machines: [], projects: [], activeTasks: [], openInboxItems: [] };
  const makeTl = (attempts, recentAttemptRaw = {}, replyEventIds = {}, attemptRawComplete = {}) => ({
    task: makeTask({
      taskId: 'tsk-win',
      projectId: 'orbit',
      title: 'Popout Task',
      goal: 'Goal',
      requiredCapability: 'code',
      state: 'running',
      updatedAt: 2000,
    }),
    attempts,
    deliveries: [],
    annotations: [],
    approvals: [],
    pendingInputs: [],
    events: [],
    boardMembers: [],
    sources: [],
    recentAttemptRaw,
    attemptRawComplete,
    replyEventIds,
  });

  // 1. Standalone live attempt subscribes to `attemptWatchRegistry` (`watch_attempts`), holds placeholder
  //    while unclosed, and mounts automatically once a live WS frame closes the fence.
  const liveInitialEvents = [{
    seq: 1, eventId: 'evt-open', streamId: 'att-live', taskId: 'tsk-win', attemptId: 'att-live', projectId: 'orbit',
    kind: 'acp.message_batch', actorId: 'r', actorKind: 'runner', visibility: 'raw_acp', createdAt: 1000,
    payload: { text: '```orbit-html id="half" title="Half Stream"\n<div>live-part1</div>' },
  }];
  const liveTl = makeTl(
    [{ attemptId: 'att-live', attemptNo: 1, taskId: 'tsk-win', projectId: 'orbit', adapter: 'agy', state: 'running', triggerKind: 'initial', startedAt: 1000 }],
    { 'att-live': liveInitialEvents },
    {},
    { 'att-live': true },
  );
  vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(liveTl);
  vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ events: liveInitialEvents, nextAfterSeq: 1, hasMore: false });
  client.setQueryData(['task-timeline', 'tsk-win'], liveTl);
  await act(async () => root.render(createElement(QueryClientProvider, { client },
    createElement(WorkspaceReady.Provider, { value: true },
      createElement(SurfaceWindowPage, { boot, taskId: 'tsk-win', surfaceRef: 'evt-open:half' })),
  )));
  await act(async () => { await new Promise((r) => setTimeout(r, 20)); });
  expect(attemptWatchRegistry.getIds()).toContain('att-live');
  expect(host.querySelectorAll('iframe')).toHaveLength(0);
  expect(host.querySelector('.html-surface-placeholder')?.textContent).toContain('正在生成交互画布 · Half Stream');

  // Live WS chunk closes the fence: SurfaceWindowPage reacts via useAttemptRaw and mounts iframe.
  await act(async () => {
    client.setQueryData(['attempt-raw', 'att-live'], [
      ...liveInitialEvents,
      {
        seq: 2, eventId: 'evt-close', streamId: 'att-live', taskId: 'tsk-win', attemptId: 'att-live', projectId: 'orbit',
        kind: 'acp.message_batch', actorId: 'r', actorKind: 'runner', visibility: 'raw_acp', createdAt: 1200,
        payload: { text: '\n<div>live-part2</div>\n```' },
      },
    ]);
  });
  await act(async () => { await new Promise((r) => setTimeout(r, 20)); });
  const liveIframe = host.querySelector('iframe.html-surface-iframe');
  expect(liveIframe).not.toBeNull();
  expect(liveIframe?.getAttribute('srcdoc')).toContain('<div>live-part2</div>');

  // 2. Folded commentary prose MUST NOT mount in SurfaceWindowPage.
  htmlSurfaceStore.resetForTests();
  client.clear();
  vi.restoreAllMocks();
  const commTl = makeTl(
    [{ attemptId: 'att-comm', attemptNo: 1, taskId: 'tsk-win', projectId: 'orbit', adapter: 'agy', state: 'succeeded', triggerKind: 'initial', startedAt: 1000, finishedAt: 2000 }],
    {
      'att-comm': [
        {
          seq: 1, eventId: 'evt-comm', streamId: 'att-comm', taskId: 'tsk-win', attemptId: 'att-comm', projectId: 'orbit',
          kind: 'acp.message_batch', actorId: 'r', actorKind: 'runner', visibility: 'raw_acp', createdAt: 1000,
          payload: { text: '```orbit-html id="hidden" title="Hidden"\n<div>secret</div>\n```', phase: 'commentary' },
        },
        {
          seq: 2, eventId: 'evt-final', streamId: 'att-comm', taskId: 'tsk-win', attemptId: 'att-comm', projectId: 'orbit',
          kind: 'acp.message_batch', actorId: 'r', actorKind: 'runner', visibility: 'raw_acp', createdAt: 1500,
          payload: { text: 'Final plain reply', phase: 'final_answer' },
        },
      ],
    },
    { 'att-comm': 'evt-final' },
    { 'att-comm': true },
  );
  vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(commTl);
  client.setQueryData(['task-timeline', 'tsk-win'], commTl);
  vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ events: commTl.recentAttemptRaw['att-comm'], nextAfterSeq: 2, hasMore: false });
  await act(async () => root.render(createElement(QueryClientProvider, { client },
    createElement(WorkspaceReady.Provider, { value: true },
      createElement(SurfaceWindowPage, { boot, taskId: 'tsk-win', surfaceRef: 'evt-comm:hidden' })),
  )));
  await act(async () => { await new Promise((r) => setTimeout(r, 20)); });
  expect(host.querySelectorAll('iframe')).toHaveLength(0);

  // 3. Settled attempt with >500 events (`attemptRawComplete: { 'att-trunc': false }`) where fence opens on page 1
  //    and closes on page 2 MUST NOT render premature truncated page-1 HTML before page 2 completes.
  htmlSurfaceStore.resetForTests();
  client.clear();
  vi.restoreAllMocks();
  const page1Events = [
    ...Array.from({ length: 499 }, (_, idx) => ({
      seq: idx + 1,
      eventId: `evt-p1-${idx + 1}`,
      streamId: 'att-trunc',
      taskId: 'tsk-win',
      attemptId: 'att-trunc',
      projectId: 'orbit',
      kind: 'acp.thought_batch',
      actorId: 'r',
      actorKind: 'runner',
      visibility: 'raw_acp',
      createdAt: 1000 + idx,
      payload: { text: 'step' },
    })),
    {
      seq: 500,
      eventId: 'evt-split',
      streamId: 'att-trunc',
      taskId: 'tsk-win',
      attemptId: 'att-trunc',
      projectId: 'orbit',
      kind: 'acp.message_batch',
      actorId: 'r',
      actorKind: 'runner',
      visibility: 'raw_acp',
      createdAt: 1500,
      payload: { text: '```orbit-html id="split" title="Split Canvas"\n<div>page 1 part</div>', phase: 'final_answer' },
    },
  ];
  const truncTl = makeTl(
    [{ attemptId: 'att-trunc', attemptNo: 1, taskId: 'tsk-win', projectId: 'orbit', adapter: 'agy', state: 'succeeded', triggerKind: 'initial', startedAt: 1000, finishedAt: 2000 }],
    { 'att-trunc': page1Events },
    { 'att-trunc': 'evt-split' },
    { 'att-trunc': false },
  );
  vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(truncTl);
  client.setQueryData(['task-timeline', 'tsk-win'], truncTl);

  let releasePage2;
  const page2Gate = new Promise((resolve) => { releasePage2 = resolve; });
  const rawSpy = vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (_aid, afterSeq = 0) => {
    if (afterSeq < 500) {
      return { events: page1Events, nextAfterSeq: 500, hasMore: true };
    }
    await page2Gate;
    return {
      events: [{
        seq: 501, eventId: 'evt-split-end', streamId: 'att-trunc', taskId: 'tsk-win', attemptId: 'att-trunc', projectId: 'orbit',
        kind: 'acp.message_batch', actorId: 'r', actorKind: 'runner', visibility: 'raw_acp', createdAt: 1600,
        payload: { text: '\n<div>page 2 part</div>\n```', phase: 'final_answer' },
      }],
      nextAfterSeq: 501,
      hasMore: false,
    };
  });

  await act(async () => root.render(createElement(QueryClientProvider, { client },
    createElement(WorkspaceReady.Provider, { value: true },
      createElement(SurfaceWindowPage, { boot, taskId: 'tsk-win', surfaceRef: 'evt-split:split' })),
  )));
  await act(async () => { await new Promise((r) => setTimeout(r, 20)); });
  // While page 2 is still in flight, MUST NOT prematurely mount truncated page-1 HTML!
  expect(host.querySelectorAll('iframe')).toHaveLength(0);

  releasePage2();
  await act(async () => { await new Promise((r) => setTimeout(r, 40)); });
  expect(rawSpy.mock.calls.length).toBeGreaterThanOrEqual(2);
  const iframe = host.querySelector('iframe.html-surface-iframe');
  expect(iframe).not.toBeNull();
  const doc = iframe?.getAttribute('srcdoc') ?? '';
  expect(doc).toContain('<div>page 1 part</div>');
  expect(doc).toContain('<div>page 2 part</div>');
});
