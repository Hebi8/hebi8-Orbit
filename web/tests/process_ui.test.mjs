// @vitest-environment happy-dom
import { createElement, act } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { vi } from 'vitest';
import { ApprovalNotice } from '../src/components/ApprovalNotice';
import { Hebi8RunInspector } from '../src/components/Hebi8RunInspector';
import { MdLinkProvider } from '../src/components/Md';
import { api } from '../src/lib/api';
import { hhmm } from '../src/lib/format';
import { buildSegments } from '../src/lib/segments';
import { readTimeline, saveTimeline, setStoredClientToken } from '../src/lib/viewCache';
import { Segments } from '../src/session/Segments';
import { useWorkbenchStore } from '../src/store/useWorkbenchStore';
import { makeChild, makeTask } from './support/sessionFixtures.ts';
import { streamAttempt, streamMessage, streamTimeline } from './support/attemptStream.mjs';

test('failed tool has no red error callout when collapsed or expanded', async () => {
  const host = document.createElement('div');
  const root = createRoot(host);
  const work = {
    kind: 'work',
    key: 'w1',
    startedAt: 1000,
    endedAt: 2000,
    items: [{
      kind: 'tool',
      key: 't1',
      step: {
        id: 't1',
        name: 'shell',
        title: 'Exit 1',
        kind: 'execute',
        command: 'go test ./...',
        exitCode: 1,
        output: 'FAIL pkg/foo',
        status: 'failed',
        verb: '运行',
        seq: 1,
      },
    }],
  };
  await act(async () => root.render(createElement(Segments, { segs: [work] })));
  expect(host.textContent).toContain('1 步操作');
  expect(host.textContent).not.toContain('过程 ·');
  expect(host.innerHTML).not.toMatch(/有步骤出错|出错|bad-t|proc-step fail/);
  await act(async () => host.querySelector('.proc-summary').click());
  expect(host.textContent).toContain('go test ./...');
  expect(host.querySelector('.proc-exit-tag')?.textContent).toBe('exit 1');
  expect(host.innerHTML).not.toMatch(/有步骤出错|出错|bad-t|proc-step fail/);
  await act(async () => root.unmount());
});

test('resolved approval notice renders nothing', () => {
  const host = document.createElement('div');
  const root = createRoot(host);
  act(() => root.render(createElement(ApprovalNotice, { approval: { state: 'consumed_allowed' } })));
  expect(host.innerHTML).toBe('');
  act(() => root.unmount());
});

test('live header omits tool counts, shows preview while collapsed, and renders thoughts directly expanded via Markdown', async () => {
  const host = document.createElement('div');
  const root = createRoot(host);
  const work = { kind: 'work', key: 'w1', startedAt: Date.now() - 3000, endedAt: Date.now(), items: [
    { kind: 'thought', key: 'th1', text: 'First **bold** thought with `code` and {{ui:seg id="inert" options="a|b"}}' },
    { kind: 'thought', key: 'th2', text: 'Second thought' },
    { kind: 'tool', key: 'tc1', step: { id: 'tc1', name: 'read', title: 'example.txt', kind: 'read', status: 'in_progress', verb: '读取', seq: 3 } },
  ] };
  await act(async () => root.render(createElement(Segments, { segs: [work], live: true })));
  expect(host.querySelector('.proc-heading').textContent).toContain('example.txt');
  expect(host.querySelector('.proc-heading').textContent).not.toContain('运行中 ');
  expect(host.querySelector('.proc-counts')).toBeNull();
  expect(host.querySelector('.proc-preview').textContent).toBe('Second thought');
  await act(async () => host.querySelector('.proc-summary').click());
  expect(host.querySelector('.proc-heading').textContent).toContain('example.txt');
  expect(host.querySelector('.proc-preview')).toBeNull();
  // Thoughts render directly expanded with zero .proc-directory-head toggle and inert GenUI markup.
  expect(host.querySelector('.proc-directory-head')).toBeNull();
  const thoughts = host.querySelectorAll('.proc-thought');
  expect(thoughts).toHaveLength(2);
  expect(thoughts[0].querySelector('strong')?.textContent).toBe('bold');
  expect(thoughts[0].querySelector('code')?.textContent).toBe('code');
  expect(thoughts[0].querySelector('.orbit-ui-inline')).toBeNull();
  expect(thoughts[1].textContent).toContain('Second thought');
  await act(async () => root.unmount());
});

test('compact and commands_update events invalidate task-timeline and stay outside raw_acp stream allowlist', async () => {
  const { collectInvalidations } = await import('../src/hooks/useRealtimeSync');
  const { isStreamableRawACPEvent } = await import('../src/lib/attemptStream');
  const compactEvent = { kind: 'acp.compact_done', visibility: 'timeline', attemptId: 'att-test', taskId: 'tsk-test', payload: { status: 'completed' } };
  expect(isStreamableRawACPEvent(compactEvent)).toBe(false);
  expect(collectInvalidations([compactEvent])).toContainEqual(['task-timeline', 'tsk-test']);
  const cmdsEvent = { kind: 'acp.commands_update', visibility: 'timeline', attemptId: 'att-test', taskId: 'tsk-test', payload: {} };
  expect(isStreamableRawACPEvent(cmdsEvent)).toBe(false);
  expect(collectInvalidations([cmdsEvent])).toContainEqual(['task-timeline', 'tsk-test']);
});

test('useRealtimeSync invalidates fleet-updates on updates.changed WS frame', async () => {
  const { QueryClient, QueryClientProvider } = await import('@tanstack/react-query');
  const { useRealtimeSync } = await import('../src/hooks/useRealtimeSync');
  const sockets = [];
  const origWS = globalThis.WebSocket;
  class FakeWS {
    static OPEN = 1;
    readyState = 1;
    constructor(url) {
      this.url = url;
      sockets.push(this);
    }
    send() {}
    close() {
      this.readyState = 3;
    }
  }
  globalThis.WebSocket = FakeWS;
  const qc = new QueryClient();
  const invalidated = [];
  const origInvalidate = qc.invalidateQueries.bind(qc);
  qc.invalidateQueries = (opts) => {
    invalidated.push(opts?.queryKey);
    return origInvalidate(opts);
  };
  function Harness() {
    useRealtimeSync(10);
    return null;
  }
  const host = document.createElement('div');
  const root = createRoot(host);
  try {
    await act(async () =>
      root.render(createElement(QueryClientProvider, { client: qc }, createElement(Harness))),
    );
    expect(sockets.length).toBe(1);
    await act(async () => {
      sockets[0].onmessage?.({ data: JSON.stringify({ type: 'updates.changed', updates: { hubVersion: 'v0.3.3' } }) });
    });
    expect(invalidated).toContainEqual(['fleet-updates']);
  } finally {
    await act(async () => root.unmount());
    globalThis.WebSocket = origWS;
  }
});

test('acknowledged in-turn text remains an independent user bubble with inline ✓✓ receipt and zero 已并入 label', async () => {
  const host = document.createElement('div');
  const root = createRoot(host);
  const input = { inputId: 'i1', body: '保留草稿和 **原始批注**', createdAt: 1000 };
  const segs = [{ kind: 'input', key: 'input-i1', input }];
  await act(async () => root.render(createElement(Segments, { segs, taskId: 't1' })));
  const ub = host.querySelector('[data-input-id="i1"] .ub');
  expect(ub.querySelector('.bub-prose')?.textContent).toBe(input.body);
  expect(ub.querySelector('[data-read-receipt="read"]')).not.toBeNull();
  expect(host.textContent).not.toContain('已并入');
  act(() => root.unmount());
});

test('bus_say editOf updates bubble in place with edited label and survives viewCache snapshot round-trip', async () => {
  const createdAt = Date.UTC(2026, 11, 26, 10, 15);
  const editedAt = Date.UTC(2026, 11, 26, 10, 19);
  const rawEvents = [
    streamMessage({ seq: 1, eventId: 'evt_say_1', taskId: 'tsk-pa', attemptId: 'att_1', projectId: '_pa', payload: { source: 'bus_say', text: '先记一下，稍后补全' }, createdAt }),
    { seq: 2, eventId: 'evt_tc_1', streamId: 'att_1', taskId: 'tsk-pa', attemptId: 'att_1', projectId: '_pa', actorKind: 'agent', actorId: 'agy', kind: 'acp.tool_call', visibility: 'raw_acp', payload: { toolCallId: 'tc_1', name: 'read', title: 'notes.md', status: 'completed' }, createdAt: createdAt + 1000 },
    streamMessage({ seq: 3, eventId: 'evt_say_1_rev', taskId: 'tsk-pa', attemptId: 'att_1', projectId: '_pa', payload: { source: 'bus_say', editOf: 'evt_say_1', phase: 'final_answer', replyTo: 'inp_1', text: '已核对完成，全部通过。' }, createdAt: editedAt }),
  ];

  setStoredClientToken('client-test');
  const qc = new QueryClient();
  const tl = streamTimeline({
    task: makeTask({ taskId: 'tsk-pa', projectId: '_pa', title: 'Hebi8' }),
    attempts: [streamAttempt({ attemptId: 'att_1', taskId: 'tsk-pa', projectId: '_pa', attemptNo: 1, state: 'succeeded' })],
  });
  qc.setQueryData(['attempt-raw', 'att_1'], rawEvents);
  saveTimeline(tl, qc);
  const restored = readTimeline('tsk-pa');
  expect(restored?.events.map((e) => e.kind)).toEqual(['acp.message_batch', 'acp.message_batch']);
  expect(restored?.events[1].payload).toMatchObject({ source: 'bus_say', editOf: 'evt_say_1', phase: 'final_answer', replyTo: 'inp_1' });

  const segs = buildSegments(restored.events);
  const host = document.createElement('div');
  const root = createRoot(host);
  try {
    await act(async () => root.render(createElement(Segments, { segs, isPA: true, taskId: 'tsk-pa' })));
    const bubbles = host.querySelectorAll('.say-msg.bus-reply-seg');
    expect(bubbles).toHaveLength(1);
    expect(bubbles[0].getAttribute('data-event-id')).toBe('evt_say_1');
    expect(bubbles[0].querySelector('.say-msg-body')?.textContent).toContain('已核对完成，全部通过。');
    expect(bubbles[0].querySelector('.say-msg-body')?.textContent).not.toContain('先记一下');
    const timeEl = bubbles[0].querySelector('.say-msg-time');
    expect(timeEl?.textContent).toBe(`${hhmm(createdAt)} · 已编辑`);
    expect(timeEl?.getAttribute('title')).toContain(hhmm(editedAt));
    expect(host.querySelector('.proc-summary')).toBeNull();
  } finally {
    await act(async () => root.unmount());
    qc.clear();
    localStorage.clear();
  }
});

test('non-PA ProcessGroup preserves expanded read-group and tool-detail state across collapse and reopen without rendering collapsed steps DOM', async () => {
  const host = document.createElement('div');
  const root = createRoot(host);
  const work = {
    kind: 'work',
    key: 'w-persist',
    startedAt: 1000,
    endedAt: 4000,
    items: [
      { kind: 'thought', key: 'th-1', text: 'Investigate module boundaries and state lifecycle.' },
      { kind: 'tool', key: 'tc-r1', step: { id: 'tc-r1', name: 'read', title: 'src/a.ts', kind: 'read', status: 'completed', verb: '读取', seq: 2 } },
      { kind: 'tool', key: 'tc-r2', step: { id: 'tc-r2', name: 'read', title: 'src/b.ts', kind: 'read', status: 'completed', verb: '读取', seq: 3 } },
      { kind: 'tool', key: 'tc-c1', step: { id: 'tc-c1', name: 'shell', title: 'pnpm test', kind: 'execute', command: 'pnpm test', exitCode: 0, output: 'All green', status: 'completed', verb: '运行', seq: 4 } },
    ],
  };

  try {
    await act(async () => root.render(createElement(Segments, { segs: [work], isPA: false })));
    expect(host.querySelector('.proc-summary')?.textContent).toContain('思考 · 3 步');
    // Collapsed by default: zero .proc-steps and zero .proc-body DOM.
    expect(host.querySelector('.proc-steps')).toBeNull();
    expect(host.querySelector('.proc-body')).toBeNull();

    // Open outer ProcessGroup: thought is directly expanded, read-group & command step can expand.
    await act(async () => host.querySelector('.proc-summary').click());
    expect(host.querySelector('.proc-steps')).not.toBeNull();
    expect(host.querySelector('.proc-thought')?.textContent).toContain('Investigate module boundaries and state lifecycle.');

    const readGroupBtn = host.querySelector('.proc-read-group > .proc-step-button');
    const cmdBtn = host.querySelector('[data-tool-kind="execute"] > .proc-step-button');
    expect(readGroupBtn.firstElementChild.classList.contains('proc-step-ico')).toBe(true);
    expect(readGroupBtn.lastElementChild.classList.contains('proc-step-trail')).toBe(true);
    expect(readGroupBtn.textContent).toContain('已读 2 个文件');

    await act(async () => readGroupBtn.click());
    await act(async () => cmdBtn.click());
    expect(host.querySelectorAll('.proc-read-files li')).toHaveLength(2);
    // Clicking a file item inside an expanded read_group opens Orbit FilePreviewModal.
    useWorkbenchStore.setState({ filePreview: null });
    await act(async () => host.querySelector('.proc-read-file-btn').click());
    expect(useWorkbenchStore.getState().filePreview).toMatchObject({ path: 'src/a.ts' });
    useWorkbenchStore.setState({ filePreview: null });
    expect(host.querySelector('[data-tool-detail="execute"]')?.textContent).toContain('All green');

    // Collapse outer ProcessGroup: zero .proc-steps DOM while collapsed.
    await act(async () => host.querySelector('.proc-summary').click());
    expect(host.querySelector('.proc-steps')).toBeNull();
    expect(host.querySelector('.proc-body')).toBeNull();

    // Re-open outer ProcessGroup: both read-group and command output stay expanded.
    await act(async () => host.querySelector('.proc-summary').click());
    expect(host.querySelector('.proc-thought')?.textContent).toContain('Investigate module boundaries and state lifecycle.');
    expect(host.querySelectorAll('.proc-read-files li')).toHaveLength(2);
    expect(host.querySelector('[data-tool-detail="execute"]')?.textContent).toContain('All green');
    expect(host.querySelector('.proc-read-group > .proc-step-button')?.getAttribute('aria-expanded')).toBe('true');
    expect(host.querySelector('[data-tool-kind="execute"] > .proc-step-button')?.getAttribute('aria-expanded')).toBe('true');
  } finally {
    await act(async () => root.unmount());
  }
});

test('process tool steps open Orbit FilePreviewModal on read clicks, expand edit diff with preview trigger, and keep detail-less rows non-expandable', async () => {
  useWorkbenchStore.setState({ filePreview: null });
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);

  const work = {
    kind: 'work',
    key: 'w-inspect',
    startedAt: 1000,
    endedAt: 8000,
    items: [
      {
        kind: 'tool',
        key: 'tc-r1',
        step: {
          id: 'tc-r1',
          name: 'read_file',
          title: 'src/connection.ts',
          kind: 'read',
          status: 'completed',
          verb: '读取',
          seq: 1,
          locations: [{ path: '/repo/src/connection.ts', line: 12, endLine: 48 }],
        },
      },
      {
        kind: 'tool',
        key: 'tc-r-fail',
        step: {
          id: 'tc-r-fail',
          name: 'read_file',
          title: 'src/locked.ts',
          kind: 'read',
          status: 'failed',
          verb: '读取',
          seq: 15,
          locations: [{ path: '/repo/src/locked.ts', line: 4 }],
          output: 'permission denied: /repo/src/locked.ts',
        },
      },
      {
        kind: 'tool',
        key: 'tc-e1',
        step: {
          id: 'tc-e1',
          name: 'edit_file',
          title: 'src/media.ts',
          kind: 'edit',
          status: 'completed',
          verb: '编辑',
          seq: 2,
          locations: [{ path: '/repo/src/media.ts', line: 20, endLine: 28 }],
          diffStats: { added: 3, removed: 1 },
          diff: '@@ -20,2 +20,4 @@\n-const a = 1;\n+const a = 2;\n+const b = 3;\n+const c = 4;',
        },
      },
      {
        kind: 'tool',
        key: 'tc-e2',
        step: {
          id: 'tc-e2',
          name: 'edit_file',
          title: 'src/nodiff.ts',
          kind: 'edit',
          status: 'completed',
          verb: '编辑',
          seq: 25,
          locations: [{ path: '/repo/src/nodiff.ts', line: 7 }],
        },
      },
      {
        kind: 'tool',
        key: 'tc-c1',
        step: {
          id: 'tc-c1',
          name: 'run_command',
          title: 'go test',
          kind: 'execute',
          command: 'go test ./internal/runner/...',
          exitCode: 2,
          output: 'FAIL TestX',
          status: 'completed',
          verb: '运行',
          seq: 3,
        },
      },
      {
        kind: 'tool',
        key: 'tc-s1',
        step: {
          id: 'tc-s1',
          name: 'grep_search',
          title: 'Search ProcessGroup',
          kind: 'search',
          args: '{\n  "query": "ProcessGroup"\n}',
          output: 'web/src/session/ProcessSteps.tsx:1',
          status: 'completed',
          verb: '搜索',
          seq: 4,
        },
      },
      {
        kind: 'tool',
        key: 'tc-legacy',
        step: {
          id: 'tc-legacy',
          name: 'other_tool',
          title: 'Legacy call',
          kind: 'other',
          status: 'completed',
          verb: '工具',
          seq: 5,
        },
      },
    ],
  };

  try {
    await act(async () =>
      root.render(
        createElement(
          MdLinkProvider,
          { taskId: 'tsk_1', attemptId: 'att_1', machineId: 'mac-node', worktreePath: '/repo' },
          createElement(Segments, { segs: [work] }),
        ),
      ),
    );
    await act(async () => host.querySelector('.proc-summary').click());

    // 1. Read row displays workspace-relative path + :L12-48 and opens FilePreviewModal on left-click.
    const readBtn = host.querySelector('[data-tool-kind="read"] > .proc-step-button');
    expect(readBtn.textContent).toContain('src/connection.ts:L12-48');
    await act(async () => readBtn.click());
    expect(useWorkbenchStore.getState().filePreview).toMatchObject({
      path: '/repo/src/connection.ts',
      line: 12,
      endLine: 48,
      taskId: 'tsk_1',
      attemptId: 'att_1',
      machineId: 'mac-node',
      workspaceRoot: '/repo',
    });

    // Right-click opens FileContextMenu.
    await act(async () => {
      readBtn.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 40, clientY: 50 }));
    });
    expect(document.body.querySelector('.file-ctx-menu')).not.toBeNull();
    await act(async () => {
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    });
    expect(document.body.querySelector('.file-ctx-menu')).toBeNull();

    // 1b. Failed read row with error snippet keeps direct left-click file preview and independent trailing error toggle.
    useWorkbenchStore.setState({ filePreview: null });
    const failedReadMainBtn = host.querySelector('.proc-step-split .proc-step-main-btn');
    const failedReadToggleBtn = host.querySelector('.proc-step-split .proc-step-trail-btn');
    expect(failedReadMainBtn?.textContent).toContain('src/locked.ts:L4');
    await act(async () => failedReadMainBtn.click());
    expect(useWorkbenchStore.getState().filePreview).toMatchObject({
      path: '/repo/src/locked.ts',
      line: 4,
    });
    expect(host.querySelector('[data-tool-detail="read"]')).toBeNull();
    await act(async () => failedReadToggleBtn.click());
    expect(host.querySelector('[data-tool-detail="read"]')?.textContent).toContain('permission denied');

    // 2. Edit row shows +3 −1, expands inline diff, and its 预览文件 button opens FilePreviewModal.
    useWorkbenchStore.setState({ filePreview: null });
    const editBtn = host.querySelector('[data-tool-kind="edit"] > .proc-step-button');
    expect(editBtn.textContent).toContain('src/media.ts:L20-28');
    expect(editBtn.querySelector('.proc-diff-stats')?.textContent).toContain('+3');
    expect(editBtn.querySelector('.proc-diff-stats')?.textContent).toContain('−1');
    await act(async () => editBtn.click());
    const diffPanel = host.querySelector('[data-tool-detail="edit"]');
    expect(diffPanel.querySelectorAll('.proc-diff-ln.is-add')).toHaveLength(3);
    expect(diffPanel.querySelectorAll('.proc-diff-ln.is-del')).toHaveLength(1);
    const previewTrigger = [...diffPanel.querySelectorAll('button')].find((b) => b.textContent.includes('预览文件'));
    await act(async () => previewTrigger.click());
    expect(useWorkbenchStore.getState().filePreview).toMatchObject({
      path: '/repo/src/media.ts',
      line: 20,
      endLine: 28,
    });

    // 2b. Edit row without diff opens FilePreviewModal directly on click.
    useWorkbenchStore.setState({ filePreview: null });
    const editBtns = host.querySelectorAll('[data-tool-kind="edit"] > .proc-step-button');
    expect(editBtns).toHaveLength(2);
    await act(async () => editBtns[1].click());
    expect(useWorkbenchStore.getState().filePreview).toMatchObject({
      path: '/repo/src/nodiff.ts',
      line: 7,
    });

    // 3. Execute row shows monospace command + muted exit 2 and expands output panel.
    const execBtn = host.querySelector('[data-tool-kind="execute"] > .proc-step-button');
    expect(execBtn.textContent).toContain('go test ./internal/runner/...');
    expect(execBtn.querySelector('.proc-exit-tag')?.textContent).toBe('exit 2');
    await act(async () => execBtn.click());
    expect(host.querySelector('[data-tool-detail="execute"]')?.textContent).toContain('FAIL TestX');

    // 4. Search row expands args + output panel.
    const searchBtn = host.querySelector('[data-tool-kind="search"] > .proc-step-button');
    await act(async () => searchBtn.click());
    expect(host.querySelector('[data-tool-detail="search"]')?.textContent).toContain('"query": "ProcessGroup"');
    expect(host.querySelector('[data-tool-detail="search"]')?.textContent).toContain('ProcessSteps.tsx:1');

    // 5. Legacy detail-less row stays non-expandable with zero button and zero dead chevron.
    const legacyLi = host.querySelector('[data-tool-kind="other"]');
    expect(legacyLi.querySelector('button')).toBeNull();
    expect(legacyLi.querySelector('.proc-chev')).toBeNull();
  } finally {
    await act(async () => root.unmount());
    useWorkbenchStore.setState({ filePreview: null });
    host.remove();
  }
});

test('Hebi8RunInspector uses concise step summary and wires MdLinkProvider for right-dock file preview', async () => {
  useWorkbenchStore.setState({ filePreview: null });
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const attempt = streamAttempt({
    attemptId: 'att_pa_1',
    taskId: 'tsk_pa',
    projectId: '_pa',
    attemptNo: 1,
    machineId: 'mac-node',
    worktreePath: '/repo',
    state: 'succeeded',
  });
  const rawEvents = [
    {
      seq: 1,
      eventId: 'ev_th',
      streamId: 'att_pa_1',
      taskId: 'tsk_pa',
      attemptId: 'att_pa_1',
      projectId: '_pa',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.thought_batch',
      visibility: 'raw_acp',
      payload: { text: 'Check config before replying.' },
      createdAt: 1100,
    },
    {
      seq: 2,
      eventId: 'ev_tc',
      streamId: 'att_pa_1',
      taskId: 'tsk_pa',
      attemptId: 'att_pa_1',
      projectId: '_pa',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.tool_call',
      visibility: 'raw_acp',
      payload: {
        toolCallId: 'tc_pa_1',
        name: 'read_file',
        title: 'docs/spec.md',
        kind: 'read',
        status: 'completed',
        locations: [{ path: '/repo/docs/spec.md', line: 8, endLine: 24 }],
      },
      createdAt: 1200,
    },
  ];
  qc.setQueryData(['attempt-raw', 'att_pa_1'], rawEvents);
  const rawSpy = vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ attemptId: 'att_pa_1', events: rawEvents });
  const tl = streamTimeline({
    task: makeTask({ taskId: 'tsk_pa', projectId: '_pa', title: 'Hebi8' }),
    attempts: [attempt],
  });
  const host = document.createElement('div');
  const root = createRoot(host);
  try {
    await act(async () =>
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(Hebi8RunInspector, {
            taskId: 'tsk_pa',
            attempt,
            tl,
            dispatchedChildren: [],
            onClose: () => {},
          }),
        ),
      ),
    );
    expect(host.textContent).toContain('执行过程 · 思考 · 1 步');
    expect(host.querySelector('.proc-thought')?.textContent).toContain('Check config before replying.');
    const readBtn = host.querySelector('[data-tool-kind="read"] > .proc-step-button');
    expect(readBtn?.textContent).toContain('docs/spec.md:L8-24');
    await act(async () => readBtn.click());
    expect(useWorkbenchStore.getState().filePreview).toMatchObject({
      path: '/repo/docs/spec.md',
      line: 8,
      endLine: 24,
      taskId: 'tsk_pa',
      attemptId: 'att_pa_1',
      machineId: 'mac-node',
      workspaceRoot: '/repo',
    });
  } finally {
    rawSpy.mockRestore();
    await act(async () => root.unmount());
    qc.clear();
    useWorkbenchStore.setState({ filePreview: null });
  }
});

test('Hebi8RunInspector renders single trailing StatusMark without status prose and opens child split view while keeping stop isolated', async () => {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const attempt = streamAttempt({
    attemptId: 'att_pa_sub',
    taskId: 'tsk_pa',
    projectId: '_pa',
    attemptNo: 1,
    state: 'succeeded',
  });
  qc.setQueryData(['attempt-raw', 'att_pa_sub'], []);
  const rawSpy = vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ attemptId: 'att_pa_sub', events: [] });
  const cancelSpy = vi.spyOn(api, 'cancelTask').mockResolvedValue({ immediateState: 'cancelled' });
  const onOpenChild = vi.fn();
  const liveChild = makeChild({
    taskId: 'tsk_pa_child_1',
    parentTaskId: 'tsk_pa',
    projectId: 'orbit',
    title: '后台分支巡检',
    state: 'running',
    preferredAdapter: 'agy',
    machineId: 'hub-node',
    currentStep: '读取测试结果',
  });
  const doneChild = makeChild({
    taskId: 'tsk_pa_child_2',
    parentTaskId: 'tsk_pa',
    projectId: 'orbit',
    title: '已完成缓存核对',
    state: 'done',
    preferredAdapter: 'agy',
    machineId: 'mac-node',
  });
  const tl = streamTimeline({
    task: makeTask({ taskId: 'tsk_pa', projectId: '_pa', title: 'Hebi8' }),
    attempts: [attempt],
  });
  const host = document.createElement('div');
  const root = createRoot(host);
  try {
    await act(async () =>
      root.render(
        createElement(
          QueryClientProvider,
          { client: qc },
          createElement(Hebi8RunInspector, {
            taskId: 'tsk_pa',
            attempt,
            tl,
            dispatchedChildren: [liveChild, doneChild],
            onOpenChild,
            onClose: () => {},
          }),
        ),
      ),
    );
    const liveRow = host.querySelector('.h8-run-child[data-bg-child-id="tsk_pa_child_1"]');
    const doneRow = host.querySelector('.h8-run-child[data-bg-child-id="tsk_pa_child_2"]');
    const openBtn = liveRow?.querySelector('button.h8-run-child-btn');
    const stopBtn = liveRow?.querySelector('button[aria-label="停止后台任务 后台分支巡检"]');
    expect(openBtn).not.toBeNull();
    expect(stopBtn).not.toBeNull();
    // Non-nested sibling buttons inside .h8-run-child.
    expect(openBtn.contains(stopBtn)).toBe(false);
    expect(stopBtn.contains(openBtn)).toBe(false);

    // Lunar Umbra contract: single trailing StatusMark after title, zero literal status words in meta.
    const liveTop = openBtn.querySelector('.h8-run-child-top');
    expect(liveTop.children).toHaveLength(2);
    expect(liveTop.firstElementChild.classList.contains('h8-run-child-ttl')).toBe(true);
    expect(liveTop.lastElementChild.getAttribute('data-status-mark')).toBe('running');
    expect(liveRow.querySelector('.h8-run-child-meta')?.textContent).toBe('hub-node · Antigravity · 读取测试结果');
    expect(liveRow.querySelector('.h8-run-child-meta')?.textContent).not.toMatch(/运行中|已完成|已结束|待审批/);

    const doneTop = doneRow.querySelector('.h8-run-child-top');
    expect(doneTop.children).toHaveLength(2);
    expect(doneTop.firstElementChild.classList.contains('h8-run-child-ttl')).toBe(true);
    expect(doneTop.lastElementChild.classList.contains('smark')).toBe(true);
    expect(doneTop.lastElementChild.getAttribute('data-status-mark')).toBeNull();
    expect(doneRow.querySelector('.h8-run-child-meta')?.textContent).toBe('mac-node · Antigravity');
    expect(doneRow.querySelector('.h8-run-child-meta')?.textContent).not.toMatch(/运行中|已完成|已结束|待审批/);

    await act(async () => openBtn.click());
    expect(onOpenChild).toHaveBeenCalledExactlyOnceWith('tsk_pa_child_1');
    expect(cancelSpy).not.toHaveBeenCalled();

    await act(async () => stopBtn.click());
    expect(cancelSpy).toHaveBeenCalledExactlyOnceWith('tsk_pa_child_1', 'stopped from run inspector');
    expect(onOpenChild).toHaveBeenCalledTimes(1);
  } finally {
    rawSpy.mockRestore();
    cancelSpy.mockRestore();
    await act(async () => root.unmount());
    qc.clear();
    useWorkbenchStore.setState({ toast: null });
  }
});
