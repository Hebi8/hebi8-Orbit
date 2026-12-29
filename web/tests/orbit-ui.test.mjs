// @vitest-environment happy-dom
import { act, createElement, Fragment } from 'react';
import { createRoot } from 'react-dom/client';
import { onlineManager, QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { DeviceRoleIcon } from '../src/components/DeviceRoleIcon';
import { Md } from '../src/components/Md';
import { OrbitUiFlow } from '../src/components/OrbitUi';
import { renderOrbitUiInfoRichText } from '../src/components/OrbitUiInfo';
import { TrymentClock } from '../src/components/TrymentClock';
import { WorkbenchIcon } from '../src/components/WorkbenchIcon';
import { useCurfew } from '../src/hooks/useCurfew';
import { ApiError, api } from '../src/lib/api';
import { composerDrafts } from '../src/lib/drafts';
import {
  ORBIT_UI_ACTION_COALESCE_MS,
  ORBIT_UI_CONTINUOUS_DEBOUNCE_MS,
  ORBIT_UI_MAX_BYTES,
  ORBIT_UI_MAX_ENTRIES,
  ORBIT_UI_MAX_INFO_BYTES,
  ORBIT_UI_STORAGE_KEY_BASE,
  evaluateOrbitUiExpr,
  orbitUiStore,
  parseOrbitUiFlowBody,
  parseOrbitUiInlineTag,
  remarkOrbitUiInline,
  stripStreamingIncompleteOrbitUiTail,
} from '../src/lib/orbitUi';
import { defaultCurfew } from '../src/lib/orbit';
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
  // Local-first invariant: on localhost with a live WS, high RTT stays in-orbit rather than false coasting.
  await act(async () => store.setState({ wsStatus: 'live', hubLatency: 900 }));
  expect(svg.querySelector('circle').getAttribute('stroke-dasharray')).toBeNull();
  await act(async () => store.setState({ hubLatency: 2500 }));
  expect(svg.querySelector('circle').getAttribute('stroke-dasharray')).toBeNull();
  // True coasting on loopback: reconnecting WS or failed probe (hubLatency === null).
  await act(async () => store.setState({ wsStatus: 'reconnecting', hubLatency: 22 }));
  expect(svg.querySelector('circle').getAttribute('stroke-dasharray')).toBe('4 6');
  await act(async () => store.setState({ wsStatus: 'live', hubLatency: null }));
  expect(svg.querySelector('circle').getAttribute('stroke-dasharray')).toBe('4 6');
  // Remote Hub origin via desktop gateway meta tag still enters coasting on high RTT (>800ms).
  const hubOriginMeta = document.createElement('meta');
  hubOriginMeta.setAttribute('name', 'orbit-hub-origin');
  hubOriginMeta.setAttribute('content', 'https://orbit.example.ts.net');
  document.head.appendChild(hubOriginMeta);
  try {
    await act(async () => store.setState({ wsStatus: 'live', hubLatency: 900 }));
    expect(svg.querySelector('circle').getAttribute('stroke-dasharray')).toBe('4 6');
  } finally {
    hubOriginMeta.remove();
  }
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

  // busReply carrying orbit-html is promoted to full-width Detail (.turn-detail-card -> .html-surface-card),
  // while <Md surfaceContext={{ isBubble: true }}> still renders de-boxed inline filament launcher.
  const htmlBubbleMd = '```orbit-html id="bub-sim" title="Bubble Sim"\n<div>hi</div>\n```';
  await act(async () => root.render(createElement(Segments, {
    segs: [{
      kind: 'busReply', key: 'br-html', eventId: 'evt-html-bub', seq: 30, createdAt: 3000,
      text: htmlBubbleMd,
    }],
    taskId: 'tsk-safe',
  })));
  expect(host.querySelector('.turn-detail-card[data-detail-surface="true"] .html-surface-card')).not.toBeNull();
  expect(host.querySelector('.say-msg')).toBeNull();

  await act(async () => root.render(createElement(Md, {
    text: htmlBubbleMd,
    surfaceContext: { taskId: 'tsk-safe', rootMessageId: 'evt-html-bub-md', isBubble: true, streaming: false },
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
    ['busd_mcp + github:* + confirm_plan', '{{ui:seg id=busd_mcp label="独立 busd/ 子模块 MCP" options="保持 busd/ 零改动（仅收口 Orbit h8o mcp-serve）*|同步把 h8o-busd mcp-serve 也合并为 4 工具"}} {{ui:toggle id=auto_gh label="已登记项目订 github:* 时自动建/启 ETag 源" value=true}} {{ui:action id=confirm_plan label="确认开干" mode=sync}}', ['busd_mcp', 'auto_gh', 'confirm_plan'], { noEm: true, noRawUi: true }],
    ['CJK + *, ~, _, URLs', '{{ui:seg id=s_one label="方案_alpha ~old~" options="保留（默认）*|切换 https://example.com/a"}} {{ui:seg id=s_two label="模式_beta ~new~" options="静音（推荐）*|提醒 https://example.com/b"}} {{ui:action id=go_url label="打开" payload="https://example.com/c?x_y=1&z=~1~" mode=sync}}', ['s_one', 's_two', 'go_url'], { noEm: true, noDel: true, noAnchor: true, noRawUi: true }],
    ['inline backtick code span + live toggle', '示例：`{{ui:seg id=lit options="A*|B"}}` 与实时开关 {{ui:toggle id=t label="github:*" value=true}}', ['t'], { code: '{{ui:seg id=lit options="A*|B"}}', noEm: true }],
    ['multi-backtick code span + starred seg', '``{{ui:seg id=lit2 options="X*|Y"}}`` 和 {{ui:seg id=live2 options="开（默认）*|关"}}', ['live2'], { code: '{{ui:seg id=lit2 options="X*|Y"}}', noEm: true }],
    ['invalid tag stays literal beside valid tag', '{{ui:unknown id=bad label="a*"}} {{ui:toggle id=good label="github:*" value=true}}', ['good'], { literal: '{{ui:unknown id=bad label="a*"}}', noEm: true }],
    ['sequential auto ordinals', '{{ui:toggle label="first_*" value=true}} {{ui:seg options="甲（推荐）*|乙"}}', ['inl-0', 'inl-1'], { noEm: true, noRawUi: true }],
    ['unclosed tag followed by valid next paragraph', '{{ui:seg id=broken options="a*"\n\n{{ui:toggle id=after label="github:*" value=true}}', ['after'], { literal: '{{ui:seg id=broken options="a*"' }],
    ['literal ORBITUIINL0T0Z prose stays untouched', 'token ORBITUIINL0T0Z stays literal next to {{ui:toggle id=safe label="github:*" value=true}}', ['safe'], { literal: 'ORBITUIINL0T0Z', noRawUi: true }],
    ['fenced markdown code block stays literal', '```markdown\n{{ui:seg id=fenced options="保持）*|同步"}} {{ui:toggle id=f2 label="github:*"}}\n```\n\n{{ui:toggle id=outside label="github:*" value=true}}', ['outside'], { codeContains: '{{ui:seg id=fenced' }],
    ['blockquote fenced code block', '> ```markdown\n> {{ui:seg id=quoted_code options="A*|B"}}\n> ```\n\n{{ui:toggle label="after-quote" value=true}}', ['inl-0'], { codeContains: '{{ui:seg id=quoted_code options="A*|B"}}' }],
    ['nested blockquote fenced code block', '> > ````markdown\n> > ```\n> > {{ui:action id=nested_danger label="nope" mode=sync}}\n> > ```\n> > ````\n\n{{ui:seg options="甲（默认）*|乙"}}', ['inl-0'], { codeContains: '{{ui:action id=nested_danger label="nope" mode=sync}}' }],
    ['indented code block', 'Intro line.\n\n    {{ui:seg id=indented_code options="A*|B"}}\n    {{ui:action id=indented_act label="nope" mode=sync}}\n\n{{ui:toggle label="after-indent" value=true}}', ['inl-0'], { codeContains: '{{ui:seg id=indented_code options="A*|B"}}' }],
    ['unclosed tag before inline code span', '{{ui:action id=broken `{{ui:action id=danger label="boom" mode=sync}}`', [], { codeContains: '{{ui:action id=danger label="boom" mode=sync}}' }],
    ['unclosed quoted tag before inline code span', '{{ui:action id=broken label="oops `{{ui:action id=danger label="boom" mode=sync}}`', [], { codeContains: '{{ui:action id=danger label="boom" mode=sync}}' }],
    ['unclosed tag before fenced code block', '{{ui:action id=broken\n```md\n{{ui:action id=danger label="boom" mode=sync}}\n```', [], { codeContains: '{{ui:action id=danger label="boom" mode=sync}}' }],
    ['unclosed quoted tag before blockquote fence', '{{ui:action id=broken label="oops\n> ```md\n> {{ui:action id=danger label="boom" mode=sync}}\n> ```', [], { codeContains: '{{ui:action id=danger label="boom" mode=sync}}' }],
    ['unclosed streaming tag crossing code span', '{{ui:action id=broken `{{ui:action id=danger label="boom" mode=sync}}', [], { streaming: true }],
    ['indented paragraph inside list item', '- first item\n\n  {{ui:toggle label="in-list" value=true}}', ['inl-0'], {}],
    ['list-first-line tilde fence', '- ~~~\n  {{ui:action id=list_tilde_nope label="nope" mode=sync}}\n  ~~~\n\n{{ui:seg options="保持）*|同步"}} {{ui:toggle label="github:*" value=true}}', ['inl-0', 'inl-1'], { codeContains: '{{ui:action id=list_tilde_nope label="nope" mode=sync}}' }],
    ['ordered-list-first-line backtick fence', '1. ```js\n   {{ui:seg id=ol_fence_nope options="A*|B"}}\n   ```\n\n{{ui:seg options="甲（推荐）*|乙"}} {{ui:toggle label="github:*" value=true}}', ['inl-0', 'inl-1'], { codeContains: '{{ui:seg id=ol_fence_nope options="A*|B"}}' }],
    ['multiline quoted attribute settled', '前文 {{ui:toggle id=ml_ok label="line1\nline2" value=true}} 后文', ['ml_ok'], {}],
    ['multiline quoted attribute streaming closed', '前文 {{ui:toggle id=ml_stream label="line1\nline2" value=true}} 后文', ['ml_stream'], { streaming: true }],
    ['unclosed multiline quoted attribute streaming tail', '前文 {{ui:toggle id=ml_keep label="ok" value=true}} {{ui:toggle id=ml_half label="line1\nline2', ['ml_keep'], { streaming: true, noRawUi: true }],
    ['bold and link siblings alongside inline controls', '**重要** [文档](https://example.com) {{ui:seg id=mix_s options="保持）*|同步"}} {{ui:toggle id=mix_t label="github:*" value=true}} **尾部**', ['mix_s', 'mix_t'], { strongs: ['重要', '尾部'], href: 'https://example.com', noRawUi: true }],
  ];

  for (const [name, md, expectedIds, opts] of cases) {
    await act(async () => root.render(createElement(Md, {
      text: md,
      surfaceContext: { taskId: 'tsk-inline-delim', rootMessageId: `msg-${name}`, isBubble: false, streaming: Boolean(opts.streaming) },
    })));
    expect([...host.querySelectorAll('.orbit-ui-inline')].map((el) => el.getAttribute('data-orbit-ui-id')), name).toEqual(expectedIds);
    if (opts.noEm) expect(host.querySelectorAll('em'), name).toHaveLength(0);
    if (opts.noDel) expect(host.querySelectorAll('del'), name).toHaveLength(0);
    if (opts.noAnchor) expect(host.querySelectorAll('a'), name).toHaveLength(0);
    if (opts.noRawUi) expect(host.textContent, name).not.toContain('{{ui:');
    if (opts.code) expect(host.querySelector('code')?.textContent, name).toBe(opts.code);
    if (opts.codeContains) expect(host.querySelector('code')?.textContent, name).toContain(opts.codeContains);
    if (opts.literal) expect(host.textContent, name).toContain(opts.literal);
    if (opts.strongs) expect([...host.querySelectorAll('strong')].map((el) => el.textContent), name).toEqual(opts.strongs);
    if (opts.href) expect(host.querySelector('a')?.getAttribute('href'), name).toBe(opts.href);
    if (!opts.literal?.includes('ORBITUIINL')) expect(host.textContent, name).not.toMatch(/ORBITUIINL\d+T\d+Z/);
  }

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

test('orbit-ui info popovers render safe strikethrough diffs with zero nested buttons and isolated click/hover events', async () => {
  const followupSpy = vi.spyOn(api, 'followup').mockResolvedValue({ task: makeTask({ taskId: 'tsk-info' }), dispatched: true });

  // 1. UTF-8 byte clamping on inline & flow info fields (<= ORBIT_UI_MAX_INFO_BYTES).
  const hugeInfo = '改'.repeat(600);
  const parsedHugeInline = parseOrbitUiInlineTag(`{{ui:toggle id="big" label="Big" info="${hugeInfo}"}}`, 0);
  expect(new TextEncoder().encode(parsedHugeInline.info).byteLength).toBeLessThanOrEqual(ORBIT_UI_MAX_INFO_BYTES);
  const parsedHugeFlow = parseOrbitUiFlowBody(
    JSON.stringify({ type: 'switch', id: 'bigf', label: 'BigF', description: hugeInfo }),
    'async',
    false,
  );
  expect(new TextEncoder().encode(parsedHugeFlow.items[0].info).byteLength).toBeLessThanOrEqual(ORBIT_UI_MAX_INFO_BYTES);

  // 2. Pure rich-text renderer handles <del>, <strong>, <code>, <br>, nested inline code, and escapes raw HTML literally.
  await act(async () => root.render(createElement(
    'div',
    { id: 'rich-probe' },
    renderOrbitUiInfoRichText('~~旧规则 `a~~b`~~ → **新规则**\n保留 `bus_say` & <script>alert(1)</script> ~~unclosed'),
  )));
  expect(host.querySelectorAll('#rich-probe script')).toHaveLength(0);
  expect(host.querySelector('#rich-probe del')?.textContent).toBe('旧规则 a~~b');
  expect(host.querySelector('#rich-probe del code')?.textContent).toBe('a~~b');
  expect(host.querySelector('#rich-probe strong')?.textContent).toBe('新规则');
  expect(host.querySelectorAll('#rich-probe br')).toHaveLength(1);
  expect(host.querySelector('#rich-probe')?.textContent).toContain('<script>alert(1)</script> ~~unclosed');

  // 3. Full Markdown rendering with inline info (including ~~del~~, **bold**, `code`, \n) and flow item + option info.
  const md = [
    '切换 {{ui:seg id="inl_seg" label="模式" options="旧*|新" info="~~旧模式~~ → **新模式** (`fast`)\\n第二行说明"}} 与 {{ui:toggle id="inl_tog" label="自动" value=false mode="sync" tooltip="仅在 `idle` 触发"}}。',
    '',
    '```orbit-ui id="info-demo" mode="sync"',
    JSON.stringify({
      type: 'seg',
      id: 'pill_seg',
      label: '策略',
      value: 'a',
      description: '控制整体调度方式',
      options: [
        { value: 'a', label: '稳健', info: '~~旧超时 30s~~ → **新超时 60s**\n字段 `timeout_sec`' },
        { value: 'b', label: '激进', tooltip: '跳过 `retry` 等待' },
      ],
    }),
    JSON.stringify({
      type: 'seg',
      id: 'row_seg',
      label: '方案',
      variant: 'rows',
      value: 'r1',
      options: [
        { value: 'r1', label: '方案一', sub: '默认路径', info: '~~旧分支~~ → **主干直通**' },
        { value: 'r2', label: '方案二', sub: '实验路径' },
      ],
    }),
    JSON.stringify({
      type: 'checks',
      id: 'chk',
      label: '守卫',
      value: ['c1'],
      options: [
        { value: 'c1', label: '隐私检查', info: '运行 `make check-privacy`' },
        { value: 'c2', label: '类型检查' },
      ],
    }),
    JSON.stringify({
      type: 'action',
      id: 'apply_now',
      label: '立即应用',
      mode: 'sync',
      info: '提交全部已选参数',
    }),
    '```',
  ].join('\n');

  await act(async () => root.render(createElement(Segments, {
    segs: [{ kind: 'msg', key: 'm-info', targetId: 'evt-info-1', text: md }],
    taskId: 'tsk-info',
  })));

  // Critical HTML validity invariant: ZERO <button> nested inside <button>!
  expect(host.querySelectorAll('button button')).toHaveLength(0);

  // Clicking ? beside a sync option pill ("激进") opens popover with rich content and NEVER selects "激进" or fires sync followup.
  const aggressiveBtn = [...host.querySelectorAll('[data-orbit-ui-id="pill_seg"] button.orbit-ui-pill')].find((b) => b.textContent === '激进');
  const aggressiveInfoBtn = host.querySelector('button[aria-label="查看「激进」详情"]');
  expect(aggressiveBtn?.getAttribute('aria-pressed')).toBe('false');
  expect(aggressiveInfoBtn).not.toBeNull();

  await act(async () => aggressiveInfoBtn.click());
  await act(async () => { await vi.advanceTimersByTimeAsync(1000); });
  expect(aggressiveBtn?.getAttribute('aria-pressed')).toBe('false');
  expect(followupSpy).not.toHaveBeenCalled();

  const pop = document.body.querySelector('[data-orbit-ui-info-popover="true"]');
  expect(pop).not.toBeNull();
  expect(pop.querySelector('code')?.textContent).toBe('retry');

  // Escape dismisses the popover cleanly.
  await act(async () => {
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
  });
  expect(document.body.querySelector('[data-orbit-ui-info-popover="true"]')).toBeNull();

  // Clicking ? beside sync option "稳健" shows <del>, <strong>, <code>, <br>, and outside click dismisses it.
  const steadyInfoBtn = host.querySelector('button[aria-label="查看「稳健」详情"]');
  await act(async () => steadyInfoBtn.click());
  const steadyPop = document.body.querySelector('[data-orbit-ui-info-popover="true"]');
  expect(steadyPop?.querySelector('del')?.textContent).toBe('旧超时 30s');
  expect(steadyPop?.querySelector('strong')?.textContent).toBe('新超时 60s');
  expect(steadyPop?.querySelector('code')?.textContent).toBe('timeout_sec');
  expect(steadyPop?.querySelectorAll('br')).toHaveLength(1);
  await act(async () => {
    document.body.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
  });
  expect(document.body.querySelector('[data-orbit-ui-info-popover="true"]')).toBeNull();

  // Inline tag info survives ~~del~~ / **bold** / `code` Markdown delimiters and opens on keyboard focus and pointer hover (with hover-bridge).
  const inlineInfoBtn = host.querySelector('.orbit-ui-inline[data-orbit-ui-id="inl_seg"] [data-orbit-ui-info-trigger="true"]');
  expect(inlineInfoBtn).not.toBeNull();
  await act(async () => { inlineInfoBtn.focus(); });
  const inlPop = document.body.querySelector('[data-orbit-ui-info-popover="true"]');
  expect(inlPop).not.toBeNull();
  expect(inlPop.querySelector('del')?.textContent).toBe('旧模式');
  expect(inlPop.querySelector('strong')?.textContent).toBe('新模式');
  expect(inlPop.querySelector('code')?.textContent).toBe('fast');
  expect(inlPop.querySelectorAll('br')).toHaveLength(1);
  await act(async () => { inlineInfoBtn.blur(); });
  expect(document.body.querySelector('[data-orbit-ui-info-popover="true"]')).toBeNull();

  // Pointer hover opens immediately, stays open across the 140ms hover-bridge onto the popover, and closes after leaving popover.
  await act(async () => { inlineInfoBtn.dispatchEvent(new MouseEvent('mouseover', { bubbles: true })); });
  const hoverPop = document.body.querySelector('[data-orbit-ui-info-popover="true"]');
  expect(hoverPop).not.toBeNull();
  await act(async () => { inlineInfoBtn.dispatchEvent(new MouseEvent('mouseout', { bubbles: true, relatedTarget: hoverPop })); });
  await act(async () => { await vi.advanceTimersByTimeAsync(60); });
  expect(document.body.querySelector('[data-orbit-ui-info-popover="true"]')).not.toBeNull();
  await act(async () => { hoverPop.dispatchEvent(new MouseEvent('mouseover', { bubbles: true })); });
  await act(async () => { await vi.advanceTimersByTimeAsync(200); });
  expect(document.body.querySelector('[data-orbit-ui-info-popover="true"]')).not.toBeNull();
  await act(async () => { hoverPop.dispatchEvent(new MouseEvent('mouseout', { bubbles: true, relatedTarget: document.body })); });
  await act(async () => { await vi.advanceTimersByTimeAsync(160); });
  expect(document.body.querySelector('[data-orbit-ui-info-popover="true"]')).toBeNull();

  // Clicking ? on a sync action NEVER fires triggerAction/followup.
  const actionInfoBtn = host.querySelector('button[aria-label="查看「立即应用」详情"]');
  await act(async () => actionInfoBtn.click());
  expect(followupSpy).not.toHaveBeenCalled();
  expect(document.body.querySelector('[data-orbit-ui-info-popover="true"]')?.textContent).toContain('提交全部已选参数');

  // Adjacent info triggers MUST stay strictly single-active (zero overlap across hover/pin/focus) and close in a single Escape press.
  const getPopovers = () => [...document.body.querySelectorAll('[data-orbit-ui-info-popover="true"]')];
  const pressEscape = () => act(async () => {
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
  });
  await pressEscape();
  expect(getPopovers()).toHaveLength(0);

  // Case 1: Hover A then immediately hover adjacent B within the 140ms hover-bridge -> only B open, 1 Escape closes all.
  await act(async () => { steadyInfoBtn.dispatchEvent(new MouseEvent('mouseover', { bubbles: true })); });
  expect(getPopovers()).toHaveLength(1);
  await act(async () => { steadyInfoBtn.dispatchEvent(new MouseEvent('mouseout', { bubbles: true, relatedTarget: aggressiveInfoBtn })); });
  await act(async () => { await vi.advanceTimersByTimeAsync(40); });
  await act(async () => { aggressiveInfoBtn.dispatchEvent(new MouseEvent('mouseover', { bubbles: true })); });
  expect(getPopovers()).toHaveLength(1);
  expect(getPopovers()[0].textContent).toContain('retry');
  await pressEscape();
  expect(getPopovers()).toHaveLength(0);

  // Case 2: Pin A then hover B -> A closes immediately (only B open), 1 Escape closes all.
  await act(async () => steadyInfoBtn.click());
  expect(getPopovers()).toHaveLength(1);
  await act(async () => { aggressiveInfoBtn.dispatchEvent(new MouseEvent('mouseover', { bubbles: true })); });
  expect(getPopovers()).toHaveLength(1);
  expect(getPopovers()[0].textContent).toContain('retry');
  await pressEscape();
  expect(getPopovers()).toHaveLength(0);

  // Case 3: Pin A then keyboard focus B -> A closes immediately (only B open), 1 Escape closes all.
  await act(async () => steadyInfoBtn.click());
  expect(getPopovers()).toHaveLength(1);
  await act(async () => { aggressiveInfoBtn.focus(); });
  expect(getPopovers()).toHaveLength(1);
  expect(getPopovers()[0].textContent).toContain('retry');
  await pressEscape();
  expect(getPopovers()).toHaveLength(0);
  await act(async () => { aggressiveInfoBtn.blur(); });

  // Case 4: Pin A then click/pin B -> only B open, 1 Escape closes all.
  await act(async () => steadyInfoBtn.click());
  await act(async () => aggressiveInfoBtn.click());
  expect(getPopovers()).toHaveLength(1);
  expect(getPopovers()[0].textContent).toContain('retry');
  await pressEscape();
  expect(getPopovers()).toHaveLength(0);

  // Case 5: Hover A -> mouseleave (arming 140ms close timer) -> Tab focus A within 140ms -> Tab blur after 140ms closes cleanly.
  await act(async () => { steadyInfoBtn.dispatchEvent(new MouseEvent('mouseover', { bubbles: true })); });
  await act(async () => { steadyInfoBtn.dispatchEvent(new MouseEvent('mouseout', { bubbles: true, relatedTarget: document.body })); });
  await act(async () => { await vi.advanceTimersByTimeAsync(40); });
  await act(async () => { steadyInfoBtn.focus(); });
  expect(getPopovers()).toHaveLength(1);
  await act(async () => { await vi.advanceTimersByTimeAsync(150); });
  expect(getPopovers()).toHaveLength(1);
  await act(async () => { steadyInfoBtn.blur(); });
  expect(getPopovers()).toHaveLength(0);
});

test('orbit-ui flowParser normalizes model-prior form wrappers and type/field synonyms, and falls back to <pre> on malformed closed blocks', async () => {
  // 1. Table-driven model-prior synonym & wrapper flattening cases.
  const formBody = JSON.stringify({
    type: 'form',
    mode: 'async',
    submitLabel: '确认变更',
    fields: [
      { type: 'radiogroup', name: 'route_mode', title: '路由模式', defaultValue: 'b', options: [{ value: 'a', label: '直连' }, { value: 'b', label: '网关' }] },
      { type: 'select', name: 'tier', title: '档位', default: 'pro', options: ['lite', 'pro'] },
      { type: 'checkboxes', name: 'guards', title: '守卫项', defaultValue: ['lint'], options: ['lint', 'test', 'privacy'] },
      { type: 'number', name: 'workers', title: '并发数', min: 1, max: 8, step: 1, defaultValue: 4 },
      { type: 'text', name: 'note', title: '说明', defaultValue: 'ready' },
    ],
  });
  const parsedForm = parseOrbitUiFlowBody(formBody, 'sync', false);
  expect(parsedForm.items.map((it) => [it.type, it.id, it.label, it.mode])).toEqual([
    ['seg', 'route_mode', '路由模式', 'async'],
    ['seg', 'tier', '档位', 'async'],
    ['checks', 'guards', '守卫项', 'async'],
    ['slider', 'workers', '并发数', 'async'],
    ['input', 'note', '说明', 'async'],
    ['action', 'row-5', '确认变更', 'async'],
  ]);
  expect(parsedForm.items[0].defaultValue).toBe('b');
  expect(parsedForm.items[1].defaultValue).toBe('pro');
  expect(parsedForm.items[2].defaultValue).toEqual(['lint']);
  expect(parsedForm.items[3].defaultValue).toBe(4);
  expect(parsedForm.items[4].defaultValue).toBe('ready');

  // Wrapper with existing inner submit/button MUST NOT append a duplicate submitLabel action; panel/group aliases also flatten.
  const panelBody = JSON.stringify({
    type: 'panel',
    submitLabel: '不应重复',
    controls: [
      { type: 'radio', name: 'env', title: '环境', options: ['dev', 'prod'] },
      { type: 'multiselect', name: 'tags', title: '标签', options: ['ui', 'bus'], defaultValue: ['ui'] },
      { type: 'range', name: 'budget', title: '预算', min: 10, max: 50, defaultValue: 30 },
      { type: 'submit', name: 'go', title: '立即执行' },
    ],
  });
  const parsedPanel = parseOrbitUiFlowBody(panelBody, 'async', false);
  expect(parsedPanel.items.map((it) => [it.type, it.id, it.label])).toEqual([
    ['seg', 'env', '环境'],
    ['checks', 'tags', '标签'],
    ['slider', 'budget', '预算'],
    ['action', 'go', '立即执行'],
  ]);

  // 2. Non-blank <pre> fallback on malformed closed block (both via <Md> and direct <OrbitUiFlow rawBody=... />).
  const malformedYaml = 'mode: balanced\nretries: 3\n# human-readable yaml';
  await act(async () => root.render(createElement(Md, {
    text: `\`\`\`orbit-ui\n${malformedYaml}\n\`\`\``,
    surfaceContext: { taskId: 'tsk-fb', rootMessageId: 'msg-fb', isBubble: false, streaming: false },
  })));
  const mdPre = host.querySelector('pre code');
  expect(mdPre).not.toBeNull();
  expect(mdPre.textContent).toContain('mode: balanced');
  expect(mdPre.textContent).toContain('retries: 3');

  await act(async () => root.render(createElement(OrbitUiFlow, {
    taskId: 'tsk-fb',
    rootMessageId: 'msg-fb-direct',
    blockId: 'ui-0',
    defaultMode: 'async',
    items: [],
    streaming: false,
    hasPendingTail: false,
    rawBody: malformedYaml,
  })));
  const directFallback = host.querySelector('pre.orbit-ui-fallback code');
  expect(directFallback).not.toBeNull();
  expect(directFallback.textContent).toBe(malformedYaml);

  // While streaming === true with 0 items, keep calm streaming placeholder rather than flashing raw fallback.
  await act(async () => root.render(createElement(OrbitUiFlow, {
    taskId: 'tsk-fb',
    rootMessageId: 'msg-fb-stream',
    blockId: 'ui-0',
    defaultMode: 'async',
    items: [],
    streaming: true,
    hasPendingTail: true,
    rawBody: '{"type":"seg"',
  })));
  expect(host.querySelector('.orbit-ui-flow.is-streaming-empty')).not.toBeNull();
  expect(host.querySelector('pre.orbit-ui-fallback')).toBeNull();
});
