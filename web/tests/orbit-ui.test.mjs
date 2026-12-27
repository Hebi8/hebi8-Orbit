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
import { ApiError, api } from '../src/lib/api';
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
import {
  ORBIT_UI_ACTION_COALESCE_MS,
  ORBIT_UI_CONTINUOUS_DEBOUNCE_MS,
  ORBIT_UI_MAX_BYTES,
  ORBIT_UI_MAX_ENTRIES,
  ORBIT_UI_STORAGE_KEY_BASE,
  evaluateOrbitUiExpr,
  orbitUiStore,
  parseOrbitUiFlowBody,
  remarkOrbitUiInline,
  stripStreamingIncompleteOrbitUiTail,
} from '../src/lib/orbitUi';
import { defaultCurfew } from '../src/lib/orbit';
import { parseHash, paths } from '../src/lib/router';
import { SurfaceWindowPage } from '../src/pages/SurfaceWindowPage';
import { Composer } from '../src/session/Composer';
import { Segments } from '../src/session/Segments';
import { SessionConversation } from '../src/session/SessionConversation';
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
  orbitUiStore.resetForTests();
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

test('orbit-html inside bus_say.detail renders full-width (isBubble=false) and resolves ~detail popout in SurfaceWindowPage', async () => {
  vi.useRealTimers();
  const detailFence = '```orbit-html id="latency-viz" title="Latency Viz" slot="top"\n<div>detail-canvas-ok</div>\n```';

  await act(async () => root.render(createElement(Segments, {
    segs: [{ kind: 'busReply', key: 'br-evt-det-surf', eventId: 'evt-det-surf', seq: 7, text: 'See interactive latency chart below.', detail: detailFence, createdAt: 1_700_000_000_000 }],
    taskId: 'tsk-det-surf',
    live: false,
  })));
  expect(host.querySelectorAll('.say-msg.bus-reply-seg')).toHaveLength(1);
  expect(host.querySelectorAll('.turn-detail-card[data-detail-surface="true"]')).toHaveLength(1);
  expect(host.querySelectorAll('.html-surface-launcher.is-bubble')).toHaveLength(0);
  expect(host.querySelector('.turn-detail-card iframe.html-surface-iframe')?.getAttribute('srcdoc')).toContain('<div>detail-canvas-ok</div>');
  expect(htmlSurfaceStore.getRecord(makeSurfaceKey('tsk-det-surf', 'evt-det-surf~detail', 'latency-viz'))?.title).toBe('Latency Viz');

  // Pop-out SurfaceWindowPage resolves `evt-det-surf~detail:latency-viz` from timeline raw events even with cold store.
  htmlSurfaceStore.resetForTests();
  client.clear();
  vi.restoreAllMocks();
  const boot = { machines: [], projects: [], activeTasks: [], openInboxItems: [] };
  const rawEvents = [{
    seq: 7, eventId: 'evt-det-surf', streamId: 'att-det', taskId: 'tsk-det-surf', attemptId: 'att-det', projectId: 'orbit',
    kind: 'acp.message_batch', actorId: 'r', actorKind: 'runner', visibility: 'raw_acp', createdAt: 1_700_000_000_000,
    payload: { source: 'bus_say', text: 'See interactive latency chart below.\n\n', detail: `${detailFence}\n\n`, phase: 'final_answer' },
  }];
  const tl = {
    task: makeTask({ taskId: 'tsk-det-surf', projectId: 'orbit', title: 'Detail Surface Task', goal: 'Goal', requiredCapability: 'code', state: 'done', updatedAt: 2000 }),
    attempts: [{ attemptId: 'att-det', attemptNo: 1, taskId: 'tsk-det-surf', projectId: 'orbit', adapter: 'agy', state: 'succeeded', triggerKind: 'initial', startedAt: 1000, finishedAt: 2000 }],
    deliveries: [], annotations: [], approvals: [], pendingInputs: [], events: [], boardMembers: [], sources: [],
    recentAttemptRaw: { 'att-det': rawEvents }, attemptRawComplete: { 'att-det': true }, replyEventIds: { 'att-det': 'evt-det-surf' },
  };
  vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(tl);
  vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ events: rawEvents, nextAfterSeq: 7, hasMore: false });
  client.setQueryData(['task-timeline', 'tsk-det-surf'], tl);

  await act(async () => root.render(createElement(QueryClientProvider, { client },
    createElement(WorkspaceReady.Provider, { value: true },
      createElement(SurfaceWindowPage, { boot, taskId: 'tsk-det-surf', surfaceRef: 'evt-det-surf~detail:latency-viz' })),
  )));
  await act(async () => { await new Promise((r) => setTimeout(r, 20)); });
  expect(host.querySelector('iframe.html-surface-iframe')?.getAttribute('srcdoc')).toContain('<div>detail-canvas-ok</div>');
});

function setRangeValue(input, nextValue) {
  const desc = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value');
  desc?.set?.call(input, String(nextValue));
  input.dispatchEvent(new Event('input', { bubbles: true }));
  input.dispatchEvent(new Event('change', { bubbles: true }));
}

test('orbit-ui streaming incomplete-tail guard hides half-streamed inline tags, progressively mounts NDJSON flow lines, and preserves user state across streaming chunks', async () => {
  // 1. Half-streamed inline tag is stripped cleanly without flashing raw markup, while earlier closed controls stay interactive.
  const partialInline = '准备调到 {{ui:seg id="conc" options="2|4*|6" label="并发"}}，并打开 {{ui:toggle id="pre';
  await act(async () => root.render(createElement(Segments, {
    segs: [{ kind: 'msg', key: 'm1', targetId: 'evt-oui-stream', text: partialInline }],
    taskId: 'tsk-oui-stream',
    live: true,
  })));
  expect(host.textContent).not.toContain('{{ui:');
  expect(host.querySelectorAll('.orbit-ui-inline[data-orbit-ui-id="conc"]')).toHaveLength(1);
  expect(host.querySelectorAll('.orbit-ui-inline[data-orbit-ui-id="pre"]')).toHaveLength(0);

  // User clicks "6" mid-stream.
  const opt6 = [...host.querySelectorAll('.orbit-ui-inline[data-orbit-ui-id="conc"] button')].find((b) => b.textContent === '6');
  await act(async () => opt6.click());
  expect(opt6.getAttribute('aria-pressed')).toBe('true');

  // 2. Streaming chunk completes inline toggle and opens an NDJSON `orbit-ui` fence with line 1 complete & line 2 partial.
  const partialFlow = [
    '准备调到 {{ui:seg id="conc" options="2|4*|6" label="并发"}}，并打开 {{ui:toggle id="pre" label="漫游预取" value=true}}：',
    '',
    '```orbit-ui id="tune-stream" mode="async"',
    '{"type":"slider","id":"mem","label":"缓存上限","min":64,"max":512,"step":32,"value":256,"unit":"MB"}',
    '{"type":"metric","id":"est","items":[{"label":"预计冷启","expr":"round(320 / $conc',
  ].join('\n');
  await act(async () => root.render(createElement(Segments, {
    segs: [{ kind: 'msg', key: 'm1', targetId: 'evt-oui-stream', text: partialFlow }],
    taskId: 'tsk-oui-stream',
    live: true,
  })));
  expect(host.textContent).not.toContain('{{ui:');
  expect(host.querySelector('.orbit-ui-inline[data-orbit-ui-id="pre"] button[role="switch"]')?.getAttribute('aria-checked')).toBe('true');
  // Completed line 1 mounts immediately while partial line 2 is silently ignored.
  const slider = host.querySelector('.orbit-ui-flow input[type="range"]');
  expect(slider).not.toBeNull();
  expect(slider.value).toBe('256');
  expect(host.querySelectorAll('.orbit-ui-row.is-metric')).toHaveLength(0);

  // User adjusts slider to 384 while stream is STILL open.
  await act(async () => setRangeValue(slider, 384));
  expect(slider.value).toBe('384');

  // 3. Final streaming chunk completes line 2 (metric) and closes the fence.
  const completedFlow = [
    '准备调到 {{ui:seg id="conc" options="2|4*|6" label="并发"}}，并打开 {{ui:toggle id="pre" label="漫游预取" value=true}}：',
    '',
    '```orbit-ui id="tune-stream" mode="async"',
    '{"type":"slider","id":"mem","label":"缓存上限","min":64,"max":512,"step":32,"value":256,"unit":"MB"}',
    '{"type":"metric","id":"est","items":[{"label":"预计冷启","expr":"round(320 / $conc + ($mem > 256 ? 15 : 0))","unit":"ms"}]}',
    '```',
  ].join('\n');
  await act(async () => root.render(createElement(Segments, {
    segs: [{ kind: 'msg', key: 'm1', targetId: 'evt-oui-stream', text: completedFlow }],
    taskId: 'tsk-oui-stream',
    live: false,
  })));

  // Both user-manipulated controls MUST retain their values (conc=6, mem=384) and live metric computes round(320/6 + 15) = 68 ms.
  const concOpt6After = [...host.querySelectorAll('.orbit-ui-inline[data-orbit-ui-id="conc"] button')].find((b) => b.textContent === '6');
  expect(concOpt6After?.getAttribute('aria-pressed')).toBe('true');
  expect(host.querySelector('.orbit-ui-flow input[type="range"]')?.value).toBe('384');
  expect(host.querySelector('[data-orbit-ui-metric="预计冷启"] .orbit-ui-metric-val')?.textContent).toBe('68 ms');

  // Helper checks: streaming tail stripper never strips inside fenced code blocks or closed inline backticks,
  // and flow parser handles both JSON array format and 24-item cap.
  expect(stripStreamingIncompleteOrbitUiTail('```md\n{{ui:seg id="x\n```')).toBe('```md\n{{ui:seg id="x\n```');
  expect(stripStreamingIncompleteOrbitUiTail('`{{ui:seg id="x` tail')).toBe('`{{ui:seg id="x` tail');
  const arrayParsed = parseOrbitUiFlowBody(
    JSON.stringify([
      { type: 'choice', id: 'plan', label: '方案', options: [{ value: 'a', label: '方案 A', sub: '稳妥' }, { value: 'b', label: '方案 B' }], value: 'a' },
      { type: 'checks', id: 'gates', label: '检查项', options: [{ value: 'p', label: '隐私' }, { value: 'h', label: '健康' }], value: ['p'] },
    ]),
    'async',
    false,
  );
  expect(arrayParsed.items).toHaveLength(2);
  expect(arrayParsed.items[0].type).toBe('seg');
  expect(arrayParsed.items[1].type).toBe('checks');
});

test('orbit-ui enforces frameless visual & safety invariants, live pure arithmetic metrics, code/user isolation, and named-group continuity', async () => {
  // Pure arithmetic parser rejects unsafe calls/unknown identifiers and supports full numeric grammar.
  expect(evaluateOrbitUiExpr('round(320 / $conc + ($mem > 256 ? 15 : 0))', (k) => (k === 'conc' ? '4' : 320))).toBe(95);
  expect(evaluateOrbitUiExpr('min(99, max(10, floor(abs(-12.7)) + ceil(1.2)))', () => undefined)).toBe(14);
  expect(evaluateOrbitUiExpr('window.alert(1)', () => undefined)).toBeNull();
  expect(evaluateOrbitUiExpr('constructor("return 1")()', () => undefined)).toBeNull();
  expect(evaluateOrbitUiExpr('1 / 0', () => undefined)).toBeNull();

  const md = [
    '行内代码 `{{ui:seg id="code_only" options="1|2"}}` 保持原样，参数为 {{ui:num id="conc" min=1 max=8 step=1 value=4 label="并发"}}。',
    '',
    '```json',
    '{"type":"slider","id":"plain_json","label":"Not UI","min":0,"max":10,"value":5}',
    '```',
    '',
    '```orbit-ui id="budget-grp" mode="async"',
    '{"type":"slider","id":"mem","label":"缓存","min":64,"max":512,"step":32,"value":256,"unit":"MB"}',
    '{"type":"metric","id":"est","items":[{"label":"预计冷启","expr":"round(320 / $conc + ($mem > 256 ? 15 : 0))","unit":"ms"}]}',
    '```',
  ].join('\n');

  await act(async () => root.render(createElement(Segments, {
    segs: [
      { kind: 'input', key: 'u1', input: { inputId: 'in1', body: '{{ui:seg id="usr" options="1|2"}}', createdAt: 1000 } },
      { kind: 'busReply', key: 'br1', eventId: 'evt-safe-1', seq: 10, createdAt: 1100, text: md },
    ],
    taskId: 'tsk-safe',
    live: false,
  })));

  // Zero outer .card / zero iframe inside orbit-ui.
  const flow = host.querySelector('.orbit-ui-flow');
  expect(flow).not.toBeNull();
  expect(flow.closest('.card')).toBeNull();
  expect(flow.querySelectorAll('iframe')).toHaveLength(0);
  // Inline code span and ordinary json fence stay plain code; user .u bubble stays plain text.
  expect(host.querySelector('code')?.textContent).toBe('{{ui:seg id="code_only" options="1|2"}}');
  expect(host.querySelectorAll('[data-orbit-ui-id="code_only"]')).toHaveLength(0);
  expect(host.querySelectorAll('[data-orbit-ui-id="plain_json"]')).toHaveLength(0);
  expect(host.querySelector('.it.u .ub')?.textContent).toContain('{{ui:seg id="usr" options="1|2"}}');
  expect(host.querySelectorAll('.it.u .orbit-ui-inline')).toHaveLength(0);

  // Metric evaluates live on slider change (256 -> 320: 80 ms -> 95 ms) and inline stepper change (4 -> 5: 79 ms).
  expect(host.querySelector('[data-orbit-ui-metric="预计冷启"] .orbit-ui-metric-val')?.textContent).toBe('80 ms');
  await act(async () => setRangeValue(host.querySelector('.orbit-ui-flow input[type="range"]'), 320));
  expect(host.querySelector('[data-orbit-ui-metric="预计冷启"] .orbit-ui-metric-val')?.textContent).toBe('95 ms');
  await act(async () => host.querySelector('button[aria-label="增加 并发"]').click());
  expect(host.querySelector('[data-orbit-ui-metric="预计冷启"] .orbit-ui-metric-val')?.textContent).toBe('79 ms');

  // Named group revision continuity: newer turn with same id="budget-grp" inherits mem=320.
  await act(async () => root.render(createElement(Segments, {
    segs: [{
      kind: 'busReply', key: 'br2', eventId: 'evt-safe-2', seq: 20, createdAt: 2000,
      text: '```orbit-ui id="budget-grp"\n{"type":"slider","id":"mem","label":"缓存","min":64,"max":512,"step":32,"value":128,"unit":"MB"}\n```',
    }],
    taskId: 'tsk-safe',
  })));
  expect(host.querySelector('.orbit-ui-flow input[type="range"]')?.value).toBe('320');

  // Standalone <Md> without surfaceContext NEVER activates orbit-ui.
  await act(async () => root.render(createElement(Md, { text: md })));
  expect(host.querySelectorAll('.orbit-ui-inline')).toHaveLength(0);
  expect(host.querySelectorAll('.orbit-ui-flow')).toHaveLength(0);
  expect(host.querySelectorAll('pre.md-code-pre')).toHaveLength(2);

  // De-boxed orbit-html bubble launcher & right-stage anchor render as inline filaments.
  await act(async () => root.render(createElement(Segments, {
    segs: [{
      kind: 'busReply', key: 'br-html', eventId: 'evt-html-bub', seq: 30, createdAt: 3000,
      text: '```orbit-html id="bub-sim" title="Bubble Sim"\n<div>hi</div>\n```',
    }],
    taskId: 'tsk-safe',
  })));
  expect(host.querySelector('.html-surface-launcher.is-bubble')?.getAttribute('data-filament')).toBe('true');

  // LRU state store stays bounded <= 128 entries.
  for (let i = 0; i < 140; i++) {
    orbitUiStore.setControlValue({
      taskId: `tsk-lru-${i}`,
      rootMessageId: `msg-${i}`,
      controlId: 'x',
      label: 'X',
      value: i,
      displayValue: String(i),
      mode: 'async',
    });
  }
  const snap = orbitUiStore.getSnapshot();
  expect(Object.keys(snap.messageValues).length + Object.keys(snap.groupValues).length).toBeLessThanOrEqual(ORBIT_UI_MAX_ENTRIES);
});

test('orbit-ui async mode stages adjustments onto Composer attachRow without stealing focus, enables empty send, submits structured block, and restores on failure', async () => {
  const task = makeTask({
    taskId: 'tsk-async',
    projectId: 'orbit',
    title: 'Async Staging',
    goal: 'Goal',
    requiredCapability: 'code',
    state: 'in_review',
    updatedAt: 2000,
  });
  composerDrafts.clear(task.taskId);

  const md = [
    '可将并发调整为 {{ui:seg id="conc" options="2|4*|6" label="并发"}}：',
    '',
    '```orbit-ui mode="async"',
    '{"type":"slider","id":"mem","label":"缓存上限","min":64,"max":512,"step":32,"value":256,"unit":"MB"}',
    '```',
  ].join('\n');

  await act(async () => root.render(createElement(QueryClientProvider, { client },
    createElement(Fragment, null,
      createElement('button', { type: 'button', id: 'keep-focus' }, 'Focus Target'),
      createElement(Segments, {
        segs: [{ kind: 'msg', key: 'm1', targetId: 'evt-async-1', text: md }],
        taskId: task.taskId,
      }),
      createElement(Composer, { task, editing: null, onEditDone: () => {} }),
    ),
  )));

  // Critical invariant: 0 staged adjustments -> ZERO attachRow/chip DOM nodes and empty Send stays disabled.
  expect(host.querySelector('.composer-attach-row')).toBeNull();
  expect(host.querySelector('.orbit-ui-stage-chip')).toBeNull();
  expect(host.querySelector('.send-icon-btn').disabled).toBe(true);

  const focusBtn = host.querySelector('#keep-focus');
  focusBtn.focus();
  expect(document.activeElement).toBe(focusBtn);

  // Modify inline seg + flow slider -> stages chip WITHOUT stealing focus to textarea and WITHOUT mutating textarea.value.
  const opt6 = [...host.querySelectorAll('.orbit-ui-inline[data-orbit-ui-id="conc"] button')].find((b) => b.textContent === '6');
  await act(async () => opt6.click());
  await act(async () => setRangeValue(host.querySelector('.orbit-ui-flow input[type="range"]'), 320));

  const chip = host.querySelector('.composer-attach-row .orbit-ui-stage-chip');
  expect(chip).not.toBeNull();
  expect(chip.textContent).toContain('已附带 2 项界面调整');
  expect(host.querySelector('textarea').value).toBe('');
  expect(document.activeElement).not.toBe(host.querySelector('textarea'));
  // Send button is now ready even with empty textarea!
  const sendBtn = host.querySelector('.send-icon-btn');
  expect(sendBtn.disabled).toBe(false);
  expect(sendBtn.className).toContain('is-ready');

  // Failed followup mutation restores the staged chip cleanly!
  const followupSpy = vi.spyOn(api, 'followup')
    .mockRejectedValueOnce(new Error('temporary hub error'))
    .mockResolvedValueOnce({ task, dispatched: true });

  await act(async () => sendBtn.click());
  await act(async () => { await vi.advanceTimersByTimeAsync(0); });
  expect(followupSpy).toHaveBeenCalledTimes(1);
  expect(followupSpy.mock.calls[0][0]).toBe(task.taskId);
  expect(followupSpy.mock.calls[0][1].message).toContain('[界面交互调整]');
  expect(followupSpy.mock.calls[0][1].message).toContain('- 并发: 6');
  expect(followupSpy.mock.calls[0][1].message).toContain('- 缓存上限: 320 MB');
  // Restored after failure:
  expect(host.querySelector('.orbit-ui-stage-chip')?.textContent).toContain('已附带 2 项界面调整');

  // Successful submit clears the chip and disables empty Send again.
  await act(async () => host.querySelector('.send-icon-btn').click());
  await act(async () => { await vi.advanceTimersByTimeAsync(0); });
  expect(followupSpy).toHaveBeenCalledTimes(2);
  expect(host.querySelector('.orbit-ui-stage-chip')).toBeNull();
  expect(host.querySelector('.composer-attach-row')).toBeNull();
  expect(host.querySelector('.send-icon-btn').disabled).toBe(true);

  // Clicking `×` clears staged adjustments immediately.
  const opt2 = [...host.querySelectorAll('.orbit-ui-inline[data-orbit-ui-id="conc"] button')].find((b) => b.textContent === '2');
  await act(async () => opt2.click());
  expect(host.querySelector('.orbit-ui-stage-chip')).not.toBeNull();
  await act(async () => host.querySelector('.orbit-ui-stage-clear').click());
  expect(host.querySelector('.orbit-ui-stage-chip')).toBeNull();
  expect(host.querySelector('.send-icon-btn').disabled).toBe(true);
});

test('orbit-ui sync mode coalesces 5 slider changes into 1 followup (inject when busy, queue wakeup when idle) and inbox mode posts silent no_wake bus_say', async () => {
  const followupSpy = vi.spyOn(api, 'followup').mockResolvedValue({ task: makeTask({ taskId: 'tsk-sync' }), dispatched: true });
  const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(() =>
    Promise.resolve(new Response(JSON.stringify({ msg_id: 'msg-1', goalTrail: [] }), { status: 200 })),
  );

  const makeSyncTl = (busy) => ({
    task: makeTask({
      taskId: 'tsk-sync',
      projectId: 'orbit',
      title: 'Continuous Sync',
      goal: 'Goal',
      requiredCapability: 'code',
      state: busy ? 'running' : 'in_review',
      activeAttemptId: busy ? 'att-run-1' : undefined,
      activeAttemptState: busy ? 'running' : undefined,
      updatedAt: 2000,
    }),
    attempts: [{
      attemptId: 'att-run-1',
      attemptNo: 1,
      taskId: 'tsk-sync',
      projectId: 'orbit',
      adapter: 'agy',
      state: busy ? 'running' : 'succeeded',
      triggerKind: 'initial',
      promptText: 'Tune cache',
      startedAt: 1000,
      finishedAt: busy ? null : 1500,
    }],
    deliveries: [],
    annotations: [],
    approvals: [],
    pendingInputs: [],
    events: [],
    boardMembers: [],
    sources: [],
    recentAttemptRaw: {
      'att-run-1': [{
        seq: 1,
        eventId: 'evt-sync-1',
        streamId: 'att-run-1',
        taskId: 'tsk-sync',
        attemptId: 'att-run-1',
        projectId: 'orbit',
        kind: 'acp.message_batch',
        actorId: 'r',
        actorKind: 'runner',
        visibility: 'raw_acp',
        createdAt: 1200,
        payload: {
          text: [
            '```orbit-ui mode="sync"',
            '{"type":"slider","id":"mem","label":"缓存上限","min":64,"max":512,"step":32,"value":128,"unit":"MB"}',
            '{"type":"action","id":"run","label":"立即压测","mode":"sync"}',
            '```',
            '',
            '```orbit-ui mode="inbox"',
            '{"type":"switch","id":"trace","label":"记录追踪","value":false}',
            '```',
          ].join('\n'),
          phase: 'final_answer',
        },
      }],
    },
    replyEventIds: { 'att-run-1': 'evt-sync-1' },
  });

  // 1. Busy session: 5 slider changes within 1.2s coalesce into ONE api.followup(..., { mode: 'inject' }).
  const busyTl = makeSyncTl(true);
  client.setQueryData(['attempt-raw', 'att-run-1'], busyTl.recentAttemptRaw['att-run-1']);
  await act(async () => root.render(createElement(QueryClientProvider, { client },
    createElement(SessionConversation, { taskId: 'tsk-sync', tl: busyTl }),
  )));

  const slider = host.querySelector('.orbit-ui-flow[data-orbit-ui-mode="sync"] input[type="range"]');
  expect(slider).not.toBeNull();
  for (const v of [160, 192, 256, 320, 384]) {
    await act(async () => setRangeValue(slider, v));
    await act(async () => { await vi.advanceTimersByTimeAsync(200); });
  }
  // Still inside debounce window -> 0 network calls so far; armed flush button is available.
  expect(followupSpy).toHaveBeenCalledTimes(0);
  expect(host.querySelector('.orbit-ui-flush-btn')).not.toBeNull();

  // Advance past the 1200ms idle debounce -> exactly 1 coalesced inject call with final value 384 MB!
  await act(async () => { await vi.advanceTimersByTimeAsync(ORBIT_UI_CONTINUOUS_DEBOUNCE_MS); });
  expect(followupSpy).toHaveBeenCalledTimes(1);
  expect(followupSpy).toHaveBeenLastCalledWith('tsk-sync', {
    message: '[界面交互调整]\n- 缓存上限: 384 MB',
    mode: 'inject',
  });
  expect(host.querySelector('.orbit-ui-flow[data-orbit-ui-mode="sync"] .orbit-ui-status')?.textContent).toContain('已同步');

  // 2. Transient Hub inject-race rejection (409 ApiError) retries once as mode: 'queue' when clicking action button.
  followupSpy
    .mockRejectedValueOnce(new ApiError(409, 'ERR_CONFLICT', 'attempt already ended'))
    .mockResolvedValueOnce({ task: makeTask({ taskId: 'tsk-sync' }), dispatched: true });
  const actionBtn = host.querySelector('.orbit-ui-action-btn');
  await act(async () => actionBtn.click());
  await act(async () => { await vi.advanceTimersByTimeAsync(0); });
  expect(followupSpy).toHaveBeenCalledTimes(3);
  expect(followupSpy.mock.calls[1][1].mode).toBe('inject');
  expect(followupSpy.mock.calls[2][1].mode).toBe('queue');
  expect(followupSpy.mock.calls[2][1].message).toContain('[界面交互操作] 立即压测');
  expect(followupSpy.mock.calls[2][1].message).toContain('- 缓存上限: 384 MB');

  // Ambiguous network error (e.g. TypeError('Failed to fetch')) MUST NOT duplicate-retry with queue.
  followupSpy.mockRejectedValueOnce(new TypeError('Failed to fetch'));
  await act(async () => actionBtn.click());
  await act(async () => { await vi.advanceTimersByTimeAsync(0); });
  expect(followupSpy).toHaveBeenCalledTimes(4);
  expect(followupSpy.mock.calls[3][1].mode).toBe('inject');

  // Offline / coasting phase MUST block sync followup completely (zero network call).
  await act(async () => store.setState({ previewPhase: 'coasting' }));
  await act(async () => actionBtn.click());
  await act(async () => { await vi.advanceTimersByTimeAsync(0); });
  expect(followupSpy).toHaveBeenCalledTimes(4);
  await act(async () => store.setState({ previewPhase: null }));

  // 3. Idle session: sync change wakes next turn via mode: 'queue'.
  const idleTl = makeSyncTl(false);
  await act(async () => root.render(createElement(QueryClientProvider, { client },
    createElement(SessionConversation, { taskId: 'tsk-sync', tl: idleTl }),
  )));
  await act(async () => setRangeValue(host.querySelector('.orbit-ui-flow[data-orbit-ui-mode="sync"] input[type="range"]'), 448));
  await act(async () => { await vi.advanceTimersByTimeAsync(ORBIT_UI_CONTINUOUS_DEBOUNCE_MS); });
  expect(followupSpy).toHaveBeenCalledTimes(5);
  expect(followupSpy).toHaveBeenLastCalledWith('tsk-sync', {
    message: '[界面交互调整]\n- 缓存上限: 448 MB',
    mode: 'queue',
  });

  // 4. mode="inbox": posts silent POST /api/v1/bus/say with wake: false and meta.no_wake: true!
  const traceSwitch = host.querySelector('.orbit-ui-flow[data-orbit-ui-mode="inbox"] button[role="switch"]');
  expect(traceSwitch).not.toBeNull();
  await act(async () => traceSwitch.click());
  await act(async () => { await vi.advanceTimersByTimeAsync(900); });
  const busCalls = fetchSpy.mock.calls.filter(([url]) => url === '/api/v1/bus/say');
  expect(busCalls).toHaveLength(1);
  const busBody = JSON.parse(busCalls[0][1].body);
  expect(busBody).toMatchObject({
    to: 'task:tsk-sync',
    priority: 'normal',
    wake: false,
    meta: { no_wake: true },
  });
  expect(busBody.body).toContain('记录追踪: 开启');
  expect(host.querySelector('.orbit-ui-flow[data-orbit-ui-mode="inbox"] .orbit-ui-status')?.textContent).toContain('已入信箱');
});

test('orbit-ui arithmetic expression parser enforces strict contract and resolves hyphenated control IDs', () => {
  expect(evaluateOrbitUiExpr('$row-0 + 10', (k) => (k === 'row-0' ? 5 : undefined))).toBe(15);
  expect(evaluateOrbitUiExpr('$mem-64', (k) => (k === 'mem' ? 256 : undefined))).toBe(192);
  expect(evaluateOrbitUiExpr('1 && 1', () => undefined)).toBeNull();
  expect(evaluateOrbitUiExpr('1 || 0', () => undefined)).toBeNull();
  expect(evaluateOrbitUiExpr('!0', () => undefined)).toBeNull();
});

test('orbit-ui streaming guard protects unclosed inline backtick code spans and avoids render loops on duplicate control IDs', async () => {
  // Unclosed inline backtick code span MUST NOT momentarily mount {{ui:action ...}} as a live button.
  await act(async () => root.render(createElement(Segments, {
    segs: [{ kind: 'msg', key: 'm-code', targetId: 'evt-stream-code', text: '示例：`{{ui:action id="danger" label="危险操作" mode="sync"}}' }],
    taskId: 'tsk-stream-guard',
    live: true,
  })));
  expect(host.querySelectorAll('.orbit-ui-inline')).toHaveLength(0);
  expect(host.querySelector('code')?.textContent).toContain('{{ui:action');

  // Two sibling blocks in the same message declaring the same control ID with different defaults MUST NOT loop.
  const duplicateIdsMd = [
    '```orbit-ui id="grp-a"',
    '{"type":"slider","id":"mem","label":"缓存 A","min":64,"max":512,"step":32,"value":128,"unit":"MB"}',
    '```',
    '',
    '```orbit-ui id="grp-b"',
    '{"type":"slider","id":"mem","label":"缓存 B","min":64,"max":512,"step":32,"value":256,"unit":"MB"}',
    '```',
  ].join('\n');
  await act(async () => root.render(createElement(Segments, {
    segs: [{ kind: 'msg', key: 'm-dup', targetId: 'evt-dup-ids', text: duplicateIdsMd }],
    taskId: 'tsk-stream-guard',
  })));
  const sliders = host.querySelectorAll('.orbit-ui-flow input[type="range"]');
  expect(sliders).toHaveLength(2);
  expect(sliders[0].value).toBe('128');
  expect(sliders[1].value).toBe('256');
});

test('orbit-ui mixed-mode actions merge async and sync controls, isolate rapid multi-group clicks, stage async group defaults, and recover on failure', async () => {
  const followupSpy = vi.spyOn(api, 'followup');

  // 1. Explicit `mode="async"` block: action without explicit mode inherits `async` and stages both untouched group defaults and the action.
  const asyncActionMd = [
    '```orbit-ui mode="async"',
    '{"type":"seg","id":"tier","label":"档位","options":["A","B"],"value":"A"}',
    '{"type":"action","id":"confirm","label":"暂存确认"}',
    '```',
  ].join('\n');
  await act(async () => root.render(createElement(Segments, {
    segs: [{ kind: 'msg', key: 'm-async-act', targetId: 'evt-async-act', text: asyncActionMd }],
    taskId: 'tsk-async-act',
  })));
  await act(async () => host.querySelector('.orbit-ui-action-btn').click());
  expect(followupSpy).not.toHaveBeenCalled();
  const stagedAsync = orbitUiStore.getStaged('tsk-async-act');
  expect(stagedAsync.map((item) => [item.controlId, item.displayValue])).toEqual([
    ['tier', 'A'],
    ['confirm', '暂存确认'],
  ]);
  orbitUiStore.clearStaged('tsk-async-act');

  // 2. Mixed-mode block (async A + sync B + sync Action): failed action preserves A; success clears A only if untouched in flight.
  const mixedMd = [
    '```orbit-ui id="mix-grp"',
    '{"type":"seg","id":"a_opt","label":"策略 A","options":["1","2"],"value":"1","mode":"async"}',
    '{"type":"seg","id":"b_opt","label":"并发 B","options":["4","8"],"value":"4","mode":"sync"}',
    '{"type":"action","id":"go","label":"立即应用","mode":"sync"}',
    '```',
  ].join('\n');
  await act(async () => root.render(createElement(Segments, {
    segs: [{ kind: 'msg', key: 'm-mix', targetId: 'evt-mix', text: mixedMd }],
    taskId: 'tsk-mix',
  })));
  const btnA2 = [...host.querySelectorAll('[data-orbit-ui-id="a_opt"] button')].find((b) => b.textContent === '2');
  const btnB8 = [...host.querySelectorAll('[data-orbit-ui-id="b_opt"] button')].find((b) => b.textContent === '8');
  await act(async () => btnA2.click());
  await act(async () => btnB8.click());
  expect(orbitUiStore.getStaged('tsk-mix').some((s) => s.controlId === 'a_opt')).toBe(true);

  followupSpy.mockRejectedValueOnce(new TypeError('network down'));
  await act(async () => host.querySelector('.orbit-ui-action-btn').click());
  await act(async () => { await vi.advanceTimersByTimeAsync(ORBIT_UI_ACTION_COALESCE_MS); });
  expect(followupSpy).toHaveBeenCalledTimes(1);
  expect(followupSpy.mock.calls[0][1].message).toContain('- 策略 A: 2');
  expect(followupSpy.mock.calls[0][1].message).toContain('- 并发 B: 8');
  expect(orbitUiStore.getStaged('tsk-mix').some((s) => s.controlId === 'a_opt')).toBe(true);

  followupSpy.mockResolvedValueOnce({ task: makeTask({ taskId: 'tsk-mix' }), dispatched: true });
  await act(async () => host.querySelector('.orbit-ui-action-btn').click());
  await act(async () => { await vi.advanceTimersByTimeAsync(0); });
  expect(followupSpy).toHaveBeenCalledTimes(2);
  expect(followupSpy.mock.calls[1][1].message).toContain('- 策略 A: 2');
  expect(followupSpy.mock.calls[1][1].message).toContain('- 并发 B: 8');
  expect(orbitUiStore.getStaged('tsk-mix')).toHaveLength(0);

  // In-flight re-edit of A while Action is pending MUST NOT be cleared when the earlier Action resolves.
  const btnA1 = [...host.querySelectorAll('[data-orbit-ui-id="a_opt"] button')].find((b) => b.textContent === '1');
  await act(async () => btnA1.click());
  let resolveInFlight;
  followupSpy.mockImplementationOnce(() => new Promise((r) => { resolveInFlight = r; }));
  await act(async () => host.querySelector('.orbit-ui-action-btn').click());
  await act(async () => btnA2.click());
  await act(async () => {
    resolveInFlight({ task: makeTask({ taskId: 'tsk-mix' }), dispatched: true });
    await vi.advanceTimersByTimeAsync(0);
  });
  expect(orbitUiStore.getStaged('tsk-mix').find((s) => s.controlId === 'a_opt')?.displayValue).toBe('2');
  orbitUiStore.clearStaged('tsk-mix');

  // 3. Rapid Action clicks across two sibling groups within 250ms MUST NOT clear unsent async items from group 1.
  followupSpy.mockClear();
  followupSpy.mockResolvedValue({ task: makeTask({ taskId: 'tsk-rapid' }), dispatched: true });
  const twoGroupMd = [
    '```orbit-ui id="g1"',
    '{"type":"seg","id":"g1_async","label":"组1策略","options":["x","y"],"value":"x","mode":"async"}',
    '{"type":"seg","id":"g1_sync","label":"组1并发","options":["1","2"],"value":"1","mode":"sync"}',
    '{"type":"action","id":"g1_act","label":"应用组1","mode":"sync"}',
    '```',
    '',
    '```orbit-ui id="g2"',
    '{"type":"seg","id":"g2_async","label":"组2策略","options":["p","q"],"value":"p","mode":"async"}',
    '{"type":"action","id":"g2_act","label":"应用组2","mode":"sync"}',
    '```',
  ].join('\n');
  await act(async () => root.render(createElement(Segments, {
    segs: [{ kind: 'msg', key: 'm-rapid', targetId: 'evt-rapid', text: twoGroupMd }],
    taskId: 'tsk-rapid',
  })));
  await act(async () => [...host.querySelectorAll('[data-orbit-ui-id="g1_async"] button')].find((b) => b.textContent === 'y').click());
  await act(async () => [...host.querySelectorAll('[data-orbit-ui-id="g1_sync"] button')].find((b) => b.textContent === '2').click());
  await act(async () => [...host.querySelectorAll('[data-orbit-ui-id="g2_async"] button')].find((b) => b.textContent === 'q').click());
  // Click group 1 action (arms 250ms coalesce due to pending g1_sync timer), then immediately click group 2 action before 250ms elapses.
  const [g1ActBtn, g2ActBtn] = host.querySelectorAll('.orbit-ui-action-btn');
  await act(async () => g1ActBtn.click());
  await act(async () => g2ActBtn.click());
  await act(async () => { await vi.advanceTimersByTimeAsync(ORBIT_UI_ACTION_COALESCE_MS + 10); });
  expect(followupSpy).toHaveBeenCalledTimes(1);
  expect(followupSpy.mock.calls[0][1].message).toContain('[界面交互操作] 应用组2');
  expect(followupSpy.mock.calls[0][1].message).toContain('- 组2策略: q');
  expect(followupSpy.mock.calls[0][1].message).not.toContain('组1策略');
  // Group 2's committed async item was cleared, while Group 1's unsent async item stays safely staged!
  expect(orbitUiStore.getStaged('tsk-rapid').map((s) => s.controlId)).toEqual(['g1_async']);
});

test('orbit-ui sync input pauses armed delivery during IME composition and coalesces blur with immediate action clicks', async () => {
  const followupSpy = vi.spyOn(api, 'followup').mockResolvedValue({ task: makeTask({ taskId: 'tsk-ime' }), dispatched: true });
  const inputMd = [
    '```orbit-ui mode="sync"',
    '{"type":"input","id":"note","label":"备注","value":""}',
    '{"type":"action","id":"send_note","label":"提交备注","mode":"sync"}',
    '```',
  ].join('\n');
  await act(async () => root.render(createElement(Segments, {
    segs: [{ kind: 'msg', key: 'm-ime', targetId: 'evt-ime', text: inputMd }],
    taskId: 'tsk-ime',
  })));
  const textInput = host.querySelector('.orbit-ui-input');
  const setTextVal = (val) => {
    const desc = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value');
    desc?.set?.call(textInput, val);
    textInput.dispatchEvent(new Event('input', { bubbles: true }));
    textInput.dispatchEvent(new Event('change', { bubbles: true }));
  };

  // Arm a sync timer with plain ASCII text, then immediately enter IME composition and wait past 1200ms:
  // armed timer MUST stay paused throughout composition and MUST NOT flush premature text or raw pinyin.
  await act(async () => setTextVal('hi'));
  await act(async () => { await vi.advanceTimersByTimeAsync(600); });
  await act(async () => { textInput.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true })); });
  await act(async () => setTextVal('hinihao'));
  await act(async () => {
    textInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', isComposing: true, bubbles: true }));
    await vi.advanceTimersByTimeAsync(ORBIT_UI_CONTINUOUS_DEBOUNCE_MS + 400);
  });
  expect(followupSpy).toHaveBeenCalledTimes(0);

  // Cancel IME back to unchanged "hi": timer resumes cleanly and flushes after debounce.
  await act(async () => {
    const desc = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value');
    desc?.set?.call(textInput, 'hi');
    textInput.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: '' }));
  });
  await act(async () => { await vi.advanceTimersByTimeAsync(ORBIT_UI_CONTINUOUS_DEBOUNCE_MS); });
  expect(followupSpy).toHaveBeenCalledTimes(1);
  expect(followupSpy.mock.calls[0][1].message).toContain('- 备注: hi');

  // Commit Chinese text "你好", then blur and immediately click Action -> coalesces into EXACTLY ONE delivery!
  followupSpy.mockClear();
  await act(async () => { textInput.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true })); });
  await act(async () => setTextVal('nihao'));
  await act(async () => {
    const desc = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value');
    desc?.set?.call(textInput, '你好');
    textInput.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: '你好' }));
  });
  await act(async () => {
    textInput.dispatchEvent(new FocusEvent('blur', { bubbles: true }));
    host.querySelector('.orbit-ui-action-btn').click();
  });
  await act(async () => { await vi.advanceTimersByTimeAsync(ORBIT_UI_ACTION_COALESCE_MS + 50); });
  expect(followupSpy).toHaveBeenCalledTimes(1);
  expect(followupSpy.mock.calls[0][1].message).toContain('[界面交互操作] 提交备注');
  expect(followupSpy.mock.calls[0][1].message).toContain('- 备注: 你好');
  expect(followupSpy.mock.calls[0][1].message).not.toContain('nihao');
});

test('orbit-ui named group inheritance clamps to new revision bounds uniformly and preserves active multi-field memory within the 16 KB storage budget', async () => {
  const followupSpy = vi.spyOn(api, 'followup').mockResolvedValue({ task: makeTask({ taskId: 'tsk-cap' }), dispatched: true });

  // 1. Named group numeric inheritance clamps uniformly across display, metric, and action.
  const v1SliderMd = '```orbit-ui id="cap-grp"\n{"type":"slider","id":"mem","label":"缓存","min":64,"max":512,"step":32,"value":256,"unit":"MB"}\n```';
  const v2SliderMd = [
    '```orbit-ui id="cap-grp"',
    '{"type":"slider","id":"mem","label":"缓存","min":64,"max":128,"step":32,"value":96,"unit":"MB"}',
    '{"type":"metric","id":"est","items":[{"label":"预算","expr":"$mem","unit":"MB"}]}',
    '{"type":"action","id":"apply","label":"应用","mode":"sync"}',
    '```',
  ].join('\n');
  await act(async () => root.render(createElement(Segments, {
    segs: [{ kind: 'msg', key: 'm1', targetId: 'evt-cap-1', text: v1SliderMd }],
    taskId: 'tsk-cap',
  })));
  await act(async () => setRangeValue(host.querySelector('.orbit-ui-flow input[type="range"]'), 480));
  await act(async () => root.render(createElement(Segments, {
    segs: [{ kind: 'msg', key: 'm2', targetId: 'evt-cap-2', text: v2SliderMd }],
    taskId: 'tsk-cap',
  })));
  expect(host.querySelector('.orbit-ui-flow input[type="range"]')?.value).toBe('128');
  expect(host.querySelector('[data-orbit-ui-metric="预算"] .orbit-ui-metric-val')?.textContent).toBe('128 MB');
  await act(async () => host.querySelector('.orbit-ui-action-btn').click());
  await act(async () => { await vi.advanceTimersByTimeAsync(0); });
  expect(followupSpy).toHaveBeenCalledTimes(1);
  expect(followupSpy.mock.calls[0][1].message).toContain('- 缓存: 128 MB');
  expect(followupSpy.mock.calls[0][1].message).not.toContain('480');

  // 2. Single oversized input clamps per-value UTF-8 bytes and overwrites older persisted snapshot.
  orbitUiStore.setControlValue({
    taskId: 'tsk-bytes',
    rootMessageId: 'evt-bytes',
    controlId: 'note',
    label: '备注',
    value: 'old-value',
    displayValue: 'old-value',
    mode: 'async',
  });
  expect(sessionStorage.getItem(ORBIT_UI_STORAGE_KEY_BASE)).toContain('old-value');

  orbitUiStore.setControlValue({
    taskId: 'tsk-bytes',
    rootMessageId: 'evt-bytes',
    controlId: 'note',
    label: '备注',
    value: '汉'.repeat(6000),
    displayValue: '汉'.repeat(6000),
    mode: 'async',
  });
  const storedRaw = sessionStorage.getItem(ORBIT_UI_STORAGE_KEY_BASE) ?? '';
  expect(new TextEncoder().encode(storedRaw).byteLength).toBeLessThanOrEqual(ORBIT_UI_MAX_BYTES);
  expect(storedRaw).not.toContain('old-value');
  const memVal = orbitUiStore.resolveControlValue({
    taskId: 'tsk-bytes',
    rootMessageId: 'evt-bytes',
    controlId: 'note',
    defaultValue: '',
  });
  expect(new TextEncoder().encode(memVal).byteLength).toBeLessThanOrEqual(ORBIT_UI_MAX_BYTES);
  expect(storedRaw).toContain(memVal);

  // 3. 5 large sibling inputs in the same active named group (> 16 KB combined) MUST keep all 5 intact in memory
  //    while clearing sessionStorage instead of silently wiping sibling keys or leaving stale storage behind.
  for (let i = 1; i <= 5; i++) {
    const chunk = `F${i}:` + 'a'.repeat(3500);
    orbitUiStore.setControlValue({
      taskId: 'tsk-multi',
      rootMessageId: 'evt-multi',
      groupId: 'big-grp',
      controlId: `field_${i}`,
      label: `字段 ${i}`,
      value: chunk,
      displayValue: chunk,
      mode: 'async',
    });
  }
  expect(sessionStorage.getItem(ORBIT_UI_STORAGE_KEY_BASE)).toBeNull();
  for (let i = 1; i <= 5; i++) {
    const kept = orbitUiStore.resolveControlValue({
      taskId: 'tsk-multi',
      rootMessageId: 'evt-multi',
      groupId: 'big-grp',
      controlId: `field_${i}`,
      defaultValue: '',
    });
    expect(kept.startsWith(`F${i}:`)).toBe(true);
    expect(kept.length).toBe(3503);
  }
});

test('orbit-ui inline tags survive Markdown delimiter characters without splitting across phrasing nodes', async () => {
  const cases = [
    {
      name: 'reported busd_mcp + github:* + confirm_plan sequence',
      md: '{{ui:seg id=busd_mcp label="独立 busd/ 子模块 MCP" options="保持 busd/ 零改动（仅收口 Orbit h8o mcp-serve）*|同步把 h8o-busd mcp-serve 也合并为 4 工具"}} {{ui:toggle id=auto_gh label="已登记项目订 github:* 时自动建/启 ETag 源" value=true}} {{ui:action id=confirm_plan label="确认开干" mode=sync}}',
      expectedIds: ['busd_mcp', 'auto_gh', 'confirm_plan'],
      expectNoEm: true,
      expectNoRawUi: true,
    },
    {
      name: 'two seg tags with CJK punctuation + *, strikethrough ~, underscores _, and URLs',
      md: '{{ui:seg id=s_one label="方案_alpha ~old~" options="保留（默认）*|切换 https://example.com/a"}} {{ui:seg id=s_two label="模式_beta ~new~" options="静音（推荐）*|提醒 https://example.com/b"}} {{ui:action id=go_url label="打开" payload="https://example.com/c?x_y=1&z=~1~" mode=sync}}',
      expectedIds: ['s_one', 's_two', 'go_url'],
      expectNoEm: true,
      expectNoDel: true,
      expectNoAnchor: true,
      expectNoRawUi: true,
    },
    {
      name: 'inline backtick code span alongside live toggle with github:*',
      md: '示例：`{{ui:seg id=lit options="A*|B"}}` 与实时开关 {{ui:toggle id=t label="github:*" value=true}}',
      expectedIds: ['t'],
      expectedCode: '{{ui:seg id=lit options="A*|B"}}',
      expectNoEm: true,
      expectNoRawUi: false,
    },
    {
      name: 'multi-backtick code span stays literal alongside live starred seg',
      md: '``{{ui:seg id=lit2 options="X*|Y"}}`` 和 {{ui:seg id=live2 options="开（默认）*|关"}}',
      expectedIds: ['live2'],
      expectedCode: '{{ui:seg id=lit2 options="X*|Y"}}',
      expectNoEm: true,
      expectNoRawUi: false,
    },
    {
      name: 'invalid tag stays literal text while adjacent valid tag mounts cleanly',
      md: '{{ui:unknown id=bad label="a*"}} {{ui:toggle id=good label="github:*" value=true}}',
      expectedIds: ['good'],
      expectLiteralText: '{{ui:unknown id=bad label="a*"}}',
      expectNoEm: true,
      expectNoRawUi: false,
    },
    {
      name: 'auto-generated inline ordinals stay sequential across pre-tokenized controls',
      md: '{{ui:toggle label="first_*" value=true}} {{ui:seg options="甲（推荐）*|乙"}}',
      expectedIds: ['inl-0', 'inl-1'],
      expectNoEm: true,
      expectNoRawUi: true,
    },
    {
      name: 'unclosed tag followed by next paragraph valid tag with delimiters',
      md: '{{ui:seg id=broken options="a*"\n\n{{ui:toggle id=after label="github:*" value=true}}',
      expectedIds: ['after'],
      expectLiteralText: '{{ui:seg id=broken options="a*"',
      expectNoRawUi: false,
    },
    {
      name: 'collision-free placeholder ignores literal ORBITUIINL0T text in prose',
      md: 'token ORBITUIINL0T0Z stays literal next to {{ui:toggle id=safe label="github:*" value=true}}',
      expectedIds: ['safe'],
      expectLiteralText: 'ORBITUIINL0T0Z',
      expectNoRawUi: true,
    },
  ];

  for (const tc of cases) {
    await act(async () => root.render(createElement(Md, {
      text: tc.md,
      surfaceContext: {
        taskId: 'tsk-inline-delim',
        rootMessageId: `msg-${tc.name}`,
        isBubble: false,
        streaming: false,
      },
    })));
    const mountedIds = [...host.querySelectorAll('.orbit-ui-inline')]
      .map((el) => el.getAttribute('data-orbit-ui-id'));
    expect(mountedIds, tc.name).toEqual(tc.expectedIds);
    if (tc.expectNoEm) expect(host.querySelectorAll('em'), tc.name).toHaveLength(0);
    if (tc.expectNoDel) expect(host.querySelectorAll('del'), tc.name).toHaveLength(0);
    if (tc.expectNoAnchor) expect(host.querySelectorAll('a'), tc.name).toHaveLength(0);
    if (tc.expectNoRawUi) expect(host.textContent, tc.name).not.toContain('{{ui:');
    if (tc.expectedCode) {
      expect(host.querySelector('code')?.textContent, tc.name).toBe(tc.expectedCode);
    }
    if (tc.expectLiteralText) {
      expect(host.textContent, tc.name).toContain(tc.expectLiteralText);
    }
  }

  // Fenced code block containing {{ui:...}} with delimiter characters stays literal code.
  const fencedMd = [
    '```markdown',
    '{{ui:seg id=fenced options="保持）*|同步"}} {{ui:toggle id=f2 label="github:*"}}',
    '```',
    '',
    '{{ui:toggle id=outside label="github:*" value=true}}',
  ].join('\n');
  await act(async () => root.render(createElement(Md, {
    text: fencedMd,
    surfaceContext: {
      taskId: 'tsk-inline-delim',
      rootMessageId: 'msg-fenced',
      isBubble: false,
      streaming: false,
    },
  })));
  expect(host.querySelector('pre code')?.textContent).toContain('{{ui:seg id=fenced');
  expect([...host.querySelectorAll('.orbit-ui-inline')].map((el) => el.getAttribute('data-orbit-ui-id'))).toEqual(['outside']);

  // Quoted fences, indented code blocks, list-nested code blocks, and unclosed tags crossing code boundaries
  // must never leak placeholders, falsely mount action buttons, or shift subsequent auto-generated ordinals.
  const boundaryCases = [
    {
      name: 'blockquote fenced code block keeps literal tag and leaves next ordinal at inl-0',
      md: [
        '> ```markdown',
        '> {{ui:seg id=quoted_code options="A*|B"}}',
        '> ```',
        '',
        '{{ui:toggle label="after-quote" value=true}}',
      ].join('\n'),
      expectedIds: ['inl-0'],
      expectedCodeContains: '{{ui:seg id=quoted_code options="A*|B"}}',
      forbidPlaceholder: true,
    },
    {
      name: 'nested blockquote fenced code block keeps literal tag and leaves next ordinal at inl-0',
      md: [
        '> > ````markdown',
        '> > ```',
        '> > {{ui:action id=nested_danger label="nope" mode=sync}}',
        '> > ```',
        '> > ````',
        '',
        '{{ui:seg options="甲（默认）*|乙"}}',
      ].join('\n'),
      expectedIds: ['inl-0'],
      expectedCodeContains: '{{ui:action id=nested_danger label="nope" mode=sync}}',
      forbidPlaceholder: true,
    },
    {
      name: 'indented code block keeps literal tag and leaves next ordinal at inl-0',
      md: [
        'Intro line.',
        '',
        '    {{ui:seg id=indented_code options="A*|B"}}',
        '    {{ui:action id=indented_act label="nope" mode=sync}}',
        '',
        '{{ui:toggle label="after-indent" value=true}}',
      ].join('\n'),
      expectedIds: ['inl-0'],
      expectedCodeContains: '{{ui:seg id=indented_code options="A*|B"}}',
      forbidPlaceholder: true,
    },
    {
      name: 'unclosed tag followed by inline code span never mounts action button inside span',
      md: '{{ui:action id=broken `{{ui:action id=danger label="boom" mode=sync}}`',
      expectedIds: [],
      expectedCodeContains: '{{ui:action id=danger label="boom" mode=sync}}',
      forbidPlaceholder: true,
    },
    {
      name: 'unclosed quoted tag followed by inline code span never mounts action button',
      md: '{{ui:action id=broken label="oops `{{ui:action id=danger label="boom" mode=sync}}`',
      expectedIds: [],
      expectedCodeContains: '{{ui:action id=danger label="boom" mode=sync}}',
      forbidPlaceholder: true,
    },
    {
      name: 'unclosed tag followed directly by fenced code block never crosses into fence',
      md: [
        '{{ui:action id=broken',
        '```md',
        '{{ui:action id=danger label="boom" mode=sync}}',
        '```',
      ].join('\n'),
      expectedIds: [],
      expectedCodeContains: '{{ui:action id=danger label="boom" mode=sync}}',
      forbidPlaceholder: true,
    },
    {
      name: 'unclosed quoted tag followed directly by blockquote fence never crosses into fence',
      md: [
        '{{ui:action id=broken label="oops',
        '> ```md',
        '> {{ui:action id=danger label="boom" mode=sync}}',
        '> ```',
      ].join('\n'),
      expectedIds: [],
      expectedCodeContains: '{{ui:action id=danger label="boom" mode=sync}}',
      forbidPlaceholder: true,
    },
    {
      name: 'unclosed tag on streaming mode crossing code span strips cleanly without mounting',
      md: '{{ui:action id=broken `{{ui:action id=danger label="boom" mode=sync}}',
      streaming: true,
      expectedIds: [],
      forbidPlaceholder: true,
    },
    {
      name: 'indented paragraph continuation inside list item still mounts live control',
      md: [
        '- first item',
        '',
        '  {{ui:toggle label="in-list" value=true}}',
      ].join('\n'),
      expectedIds: ['inl-0'],
      forbidPlaceholder: true,
    },
    {
      name: 'list-first-line tilde fence keeps literal code and mounts following starred controls as inl-0/inl-1',
      md: [
        '- ~~~',
        '  {{ui:action id=list_tilde_nope label="nope" mode=sync}}',
        '  ~~~',
        '',
        '{{ui:seg options="保持）*|同步"}} {{ui:toggle label="github:*" value=true}}',
      ].join('\n'),
      expectedIds: ['inl-0', 'inl-1'],
      expectedCodeContains: '{{ui:action id=list_tilde_nope label="nope" mode=sync}}',
      forbidPlaceholder: true,
    },
    {
      name: 'ordered-list-first-line backtick fence keeps literal code and mounts following starred controls as inl-0/inl-1',
      md: [
        '1. ```js',
        '   {{ui:seg id=ol_fence_nope options="A*|B"}}',
        '   ```',
        '',
        '{{ui:seg options="甲（推荐）*|乙"}} {{ui:toggle label="github:*" value=true}}',
      ].join('\n'),
      expectedIds: ['inl-0', 'inl-1'],
      expectedCodeContains: '{{ui:seg id=ol_fence_nope options="A*|B"}}',
      forbidPlaceholder: true,
    },
    {
      name: 'multiline quoted attribute mounts cleanly when settled',
      md: '前文 {{ui:toggle id=ml_ok label="line1\nline2" value=true}} 后文',
      streaming: false,
      expectedIds: ['ml_ok'],
      forbidPlaceholder: true,
    },
    {
      name: 'multiline quoted attribute mounts cleanly when streaming and closed',
      md: '前文 {{ui:toggle id=ml_stream label="line1\nline2" value=true}} 后文',
      streaming: true,
      expectedIds: ['ml_stream'],
      forbidPlaceholder: true,
    },
    {
      name: 'unclosed multiline quoted attribute strips only the tail while streaming',
      md: '前文 {{ui:toggle id=ml_keep label="ok" value=true}} {{ui:toggle id=ml_half label="line1\nline2',
      streaming: true,
      expectedIds: ['ml_keep'],
      expectNoRawUi: true,
      forbidPlaceholder: true,
    },
    {
      name: 'normal bold and link siblings stay intact alongside split-delimiter inline controls',
      md: '**重要** [文档](https://example.com) {{ui:seg id=mix_s options="保持）*|同步"}} {{ui:toggle id=mix_t label="github:*" value=true}} **尾部**',
      expectedIds: ['mix_s', 'mix_t'],
      expectedStrongTexts: ['重要', '尾部'],
      expectedLinkHref: 'https://example.com',
      expectNoRawUi: true,
      forbidPlaceholder: true,
    },
  ];

  for (const tc of boundaryCases) {
    await act(async () => root.render(createElement(Md, {
      text: tc.md,
      surfaceContext: {
        taskId: 'tsk-inline-boundaries',
        rootMessageId: `msg-${tc.name}`,
        isBubble: false,
        streaming: Boolean(tc.streaming),
      },
    })));
    const mountedIds = [...host.querySelectorAll('.orbit-ui-inline')]
      .map((el) => el.getAttribute('data-orbit-ui-id'));
    expect(mountedIds, tc.name).toEqual(tc.expectedIds);
    if (tc.expectedCodeContains) {
      expect(host.querySelector('code')?.textContent, tc.name).toContain(tc.expectedCodeContains);
    }
    if (tc.expectedStrongTexts) {
      expect([...host.querySelectorAll('strong')].map((el) => el.textContent), tc.name).toEqual(tc.expectedStrongTexts);
    }
    if (tc.expectedLinkHref) {
      expect(host.querySelector('a')?.getAttribute('href'), tc.name).toBe(tc.expectedLinkHref);
    }
    if (tc.expectNoRawUi) {
      expect(host.textContent, tc.name).not.toContain('{{ui:');
    }
    if (tc.forbidPlaceholder) {
      expect(host.textContent, tc.name).not.toMatch(/ORBITUIINL\d+T\d+Z/);
    }
  }

  // Direct remarkOrbitUiInline() call without pre-tokenization continues to work.
  const directTree = {
    type: 'root',
    children: [{
      type: 'paragraph',
      children: [{ type: 'text', value: 'Go {{ui:toggle label="direct" value=true}} {{ui:seg options="A*|B"}}' }],
    }],
  };
  remarkOrbitUiInline()(directTree);
  const directSpecs = directTree.children[0].children
    .filter((n) => n.type === 'orbitUiInline')
    .map((n) => JSON.parse(n.data.hProperties['data-orbit-ui-inline']));
  expect(directSpecs.map((s) => s.id)).toEqual(['inl-0', 'inl-1']);
});
