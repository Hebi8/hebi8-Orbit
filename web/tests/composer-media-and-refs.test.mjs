// @vitest-environment happy-dom
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider, useQuery } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { api } from '../src/lib/api';
import { composerDrafts } from '../src/lib/drafts';
import { hhmm } from '../src/lib/format';
import { formatReviewPointsBlock, reviewPointsStore } from '../src/lib/humanPromptBlocks';
import {
  detectInlineRefTrigger,
  stripInlineRefToken,
} from '../src/lib/inlineRefTrigger';
import {
  formatMCPNamesCSV,
  normalizeMCPNames,
  parseMCPNamesCSV,
  toggleMCPName,
} from '../src/lib/mcp';
import { mergePromptAttachments, sha256FallbackHex } from '../src/lib/mediaUpload';
import { NewThreadPage } from '../src/pages/NewThreadPage';
import { createPreviewApi } from '../src/preview/api';
import { Composer } from '../src/session/Composer';
import { QueueBubbles } from '../src/session/QueueBubbles';
import { RightCard } from '../src/session/RightCard';
import { SessionConversation } from '../src/session/SessionConversation';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';
import { forbidNetwork } from './support/noNetwork.mjs';

forbidNetwork();

const liveApi = { ...api };
let host, root, qc, mock, boot;

const flush = async () => {
  await act(async () => {
    await new Promise((r) => setTimeout(r, 25));
  });
};

const setTextarea = async (ta, val, caret = val.length) => {
  await act(async () => {
    const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
    setter.call(ta, val);
    try {
      ta.setSelectionRange(caret, caret);
    } catch {
      // ignore
    }
    ta.dispatchEvent(new Event('input', { bubbles: true }));
    ta.dispatchEvent(new Event('change', { bubbles: true }));
  });
  await flush();
};

beforeEach(async () => {
  localStorage.clear();
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  qc = new QueryClient({ defaultOptions: { queries: { retry: false, networkMode: 'always' } } });
  store.setState({ curfewActive: false, previewPhase: null, wsStatus: 'live', toast: null });
  mock = createPreviewApi(Date.UTC(2026, 11, 26, 12, 0));
  Object.assign(api, mock);
  boot = await mock.bootstrap();
  qc.setQueryData(['bootstrap'], boot);
  composerDrafts.clear('lunar');
  composerDrafts.clear('field');
  composerDrafts.clear('busy-task');
});

afterEach(async () => {
  await act(async () => root.unmount());
  qc.clear();
  host.remove();
  document.querySelectorAll('.mobile-sheet-scrim, dialog.media-lightbox').forEach((el) => el.remove());
  localStorage.clear();
  Object.assign(api, liveApi);
  vi.restoreAllMocks();
});

describe('media upload helpers, inline ref parsing, and draft isolation', () => {
  it('verifies SHA-256 fallback digests and caps concurrent attachment merges at 8', () => {
    expect(sha256FallbackHex(new Uint8Array())).toBe(
      'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855',
    );
    expect(sha256FallbackHex(new TextEncoder().encode('abc'))).toBe(
      'ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad',
    );

    const makeAtt = (n) => ({
      sha256: String(n).padStart(64, '0'),
      name: `f-${n}.png`,
      mimeType: 'image/png',
      sizeBytes: 10,
    });
    const batch1 = Array.from({ length: 5 }, (_, i) => makeAtt(i + 1));
    const batch2 = [makeAtt(1), ...Array.from({ length: 5 }, (_, i) => makeAtt(i + 6))];
    const { merged, overflowed } = mergePromptAttachments(batch1, batch2, 8);
    expect(merged).toHaveLength(8);
    expect(overflowed).toBe(2);
  });

  it('parses @ and /ref triggers and keeps per-session drafts isolated', () => {
    expect(detectInlineRefTrigger('check @orb', 10)).toEqual({ kind: 'at', start: 6, end: 10, query: 'orb' });
    expect(detectInlineRefTrigger('mail user@example.com', 21)).toBeNull();
    expect(detectInlineRefTrigger('see /ref lunar', 14)).toEqual({ kind: 'slash-ref', start: 4, end: 14, query: 'lunar' });
    expect(stripInlineRefToken('hello @orb world', 6, 10)).toEqual({ text: 'hello world', caret: 6 });

    // Separate task drafts occupy independent keys.
    const parentAtt = { sha256: 'a'.repeat(64), name: 'keep.png', mimeType: 'image/png', sizeBytes: 12 };
    composerDrafts.set('lunar', { text: '', refIds: ['tsk_ref_1'], attachments: [parentAtt] });
    composerDrafts.set('field', { text: 'other note', refIds: [] });
    composerDrafts.clear('field');
    expect(composerDrafts.get('lunar').attachments).toEqual([parentAtt]);
    expect(composerDrafts.get('lunar').refIds).toEqual(['tsk_ref_1']);
  });
});

describe('Composer multimedia upload, queue mode, and @ / /ref reference selection', () => {
  it('uploads pasted and dropped files purely in-memory in preview, opens lightbox, and submits empty-text attachments', async () => {
    const tl = await mock.getTaskTimeline('lunar');
    const followupSpy = vi.spyOn(api, 'followup');

    await act(async () =>
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(Composer, {
            task: tl.task,
            editing: null,
            onEditDone: () => {},
            machines: boot.machines,
            projects: boot.projects,
            machineId: 'mac-node',
          }),
        ),
      ),
    );
    await flush();

    // Desktop footer swaps the retired ref button for Media upload; mobile sheet keeps both triggers.
    const metaBar = host.querySelector('.composer-meta-bar');
    expect(metaBar.querySelector('[aria-label="添加媒体或文件"]')).not.toBeNull();
    expect(metaBar.querySelector('[aria-label="引用对话"]')).toBeNull();

    await act(async () => host.querySelector('.composer-mobile-tune').click());
    await flush();
    const sheet = document.body.querySelector('.mobile-sheet');
    expect(sheet.querySelector('[aria-label="添加媒体或文件"]')).not.toBeNull();
    expect(sheet.querySelector('[aria-label="引用对话"]')).not.toBeNull();
    await act(async () => sheet.querySelector('[aria-label="关闭会话配置"]').click());
    await flush();

    const ta = host.querySelector('textarea');
    const imgFile = new File([new Uint8Array([137, 80, 78, 71, 13, 10, 26, 10])], 'shot.png', { type: 'image/png' });
    await act(async () => {
      const pasteEv = new Event('paste', { bubbles: true, cancelable: true });
      Object.defineProperty(pasteEv, 'clipboardData', {
        value: { files: [imgFile], items: [], getData: () => '' },
      });
      ta.dispatchEvent(pasteEv);
    });
    await flush();

    const dropFile = new File([new Uint8Array([1, 2, 3, 4])], 'notes.pdf', { type: 'application/pdf' });
    await act(async () => {
      const dropEv = new Event('drop', { bubbles: true, cancelable: true });
      Object.defineProperty(dropEv, 'dataTransfer', {
        value: { types: ['Files'], files: [dropFile], items: [], dropEffect: 'none' },
      });
      host.querySelector('.composer').dispatchEvent(dropEv);
    });
    await flush();

    const chips = host.querySelector('.media-chips');
    const imgTile = chips.querySelector('.media-chip.is-image-tile');
    expect(imgTile).not.toBeNull();
    expect(imgTile.getAttribute('title')).toContain('shot.png');
    expect(imgTile.querySelector('.media-chip-meta')).toBeNull();
    expect(imgTile.querySelector('.media-chip-preview')?.getAttribute('aria-label')).toBe('预览 shot.png');
    expect(chips.querySelector('.media-chip.is-file')?.textContent).toContain('notes.pdf');

    await act(async () => chips.querySelector('.media-chip-preview').click());
    await flush();
    const lightbox = document.body.querySelector('dialog.media-lightbox');
    expect(lightbox).not.toBeNull();
    await act(async () => lightbox.querySelector('[aria-label="关闭原图"]').click());
    await flush();

    const sendBtn = host.querySelector('.send-icon-btn');
    expect(sendBtn.disabled).toBe(false);
    await act(async () => sendBtn.click());
    await flush();

    expect(followupSpy).toHaveBeenCalledTimes(1);
    const [, sentReq] = followupSpy.mock.calls[0];
    expect(sentReq.message).toBe('');
    expect(sentReq.attachments.map((a) => a.name)).toEqual(['shot.png', 'notes.pdf']);
    expect(composerDrafts.get('lunar')).toEqual({ text: '', refIds: [] });
  });

  it('queues attachment follow-ups on busy sessions and renders thumbnails on human and queued bubbles', async () => {
    const baseTl = await mock.getTaskTimeline('lunar');
    const bytes = new Uint8Array([137, 80, 78, 71, 1, 2, 3]);
    const sha = sha256FallbackHex(bytes);
    await api.uploadBlob(sha, new File([bytes], 'busy.png', { type: 'image/png' }));
    const att = { sha256: sha, name: 'busy.png', mimeType: 'image/png', sizeBytes: bytes.length };

    const busyTl = {
      ...baseTl,
      annotations: [],
      task: { ...baseTl.task, taskId: 'busy-task', state: 'running', activeAttemptId: 'busy-a1', activeAttemptState: 'running' },
      attempts: [{ ...baseTl.attempts[0], attemptId: 'busy-a1', taskId: 'busy-task', state: 'running', promptText: 'check', attachments: [att] }],
      pendingInputs: [{
        inputId: 'inp-q1', taskId: 'busy-task', projectId: baseTl.task.projectId, kind: 'followup',
        source: 'human', body: '', payload: { mode: 'queue', attachments: [att] }, position: 1, state: 'queued',
        createdAt: Date.now(), updatedAt: Date.now(),
      }],
    };
    const followupSpy = vi.spyOn(api, 'followup').mockResolvedValue({
      mode: 'queue', task: busyTl.task, pendingInput: busyTl.pendingInputs[0], dispatched: false,
    });
    composerDrafts.set('busy-task', { text: '', refIds: [], attachments: [att] });

    await act(async () =>
      root.render(h(QueryClientProvider, { client: qc }, h(SessionConversation, { taskId: 'busy-task', tl: busyTl, boot }))),
    );
    await flush();

    expect(host.querySelector('.it.u .prompt-media-images.is-single .prompt-media-thumb-btn')).not.toBeNull();
    expect(host.querySelector('.qb .prompt-media-images.is-single .prompt-media-thumb-btn')).not.toBeNull();

    // Two or more image attachments render in a dedicated 2-up `.prompt-media-images.is-grid` container.
    const att2 = { sha256: sha256FallbackHex(new Uint8Array([1, 9, 8, 7])), name: 'busy-2.png', mimeType: 'image/png', sizeBytes: 4 };
    await api.uploadBlob(att2.sha256, new File([new Uint8Array([1, 9, 8, 7])], 'busy-2.png', { type: 'image/png' }));
    const multiImgTl = {
      ...busyTl,
      attempts: [{ ...busyTl.attempts[0], attachments: [att, att2] }],
    };
    await act(async () =>
      root.render(h(QueryClientProvider, { client: qc }, h(SessionConversation, { taskId: 'busy-task', tl: multiImgTl, boot }))),
    );
    await flush();
    expect(host.querySelector('.it.u .prompt-media-images.is-grid')?.getAttribute('data-image-count')).toBe('2');
    expect(host.querySelectorAll('.it.u .prompt-media-images.is-grid .prompt-media-thumb-btn')).toHaveLength(2);

    const sendBtn = host.querySelector('.composer .running-send-main');
    expect(sendBtn.getAttribute('data-running-send-mode')).toBe('queue');
    await act(async () => sendBtn.click());
    await flush();
    expect(followupSpy.mock.calls[0][1].mode).toBe('queue');
  });

  it('opens @ and /ref conversation reference menus, toggles refIds, and intercepts Enter on empty /ref matches', async () => {
    const tl = await mock.getTaskTimeline('lunar');
    const followupSpy = vi.spyOn(api, 'followup');

    await act(async () =>
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(Composer, {
            task: tl.task, editing: null, onEditDone: () => {},
            machines: boot.machines, projects: boot.projects, machineId: 'mac-node',
          }),
        ),
      ),
    );
    await flush();

    const ta = host.querySelector('textarea');
    await setTextarea(ta, '@');
    const opts = [...host.querySelectorAll('.inline-ref-menu .inline-ref-item')];
    expect(opts.length).toBeGreaterThan(0);
    expect(host.querySelector('.inline-ref-menu').textContent).not.toContain('协作成员');
    await act(async () => opts[0].click());
    await flush();
    expect(composerDrafts.get('lunar').refIds).toHaveLength(1);
    expect(ta.value).toBe('');

    await setTextarea(ta, '/ref');
    await act(async () => {
      ta.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
    });
    await flush();
    expect(ta.value).toBe('/ref ');
    const unchecked = [...host.querySelectorAll('.inline-ref-menu .inline-ref-item')].find((el) => !el.classList.contains('is-checked'));
    await act(async () => unchecked.click());
    await flush();
    expect(composerDrafts.get('lunar').refIds).toHaveLength(2);
    expect(ta.value).toBe('');

    // Unmatched `/ref ...` keeps menu open and intercepts plain Enter instead of submitting raw query.
    await setTextarea(ta, '/ref nonexistent_zzz_999');
    await act(async () => {
      ta.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
    });
    await flush();
    expect(followupSpy).not.toHaveBeenCalled();
  });

  it('hides interactive Composer and renders a read-only notice when viewing a native subagent worker stream', async () => {
    const tl = await mock.getTaskTimeline('lunar');
    vi.spyOn(api, 'getWorkerStream').mockResolvedValue({
      taskId: 'lunar',
      workerName: 'native-helper',
      privateStreamAvailable: false,
      events: [],
    });

    await act(async () =>
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(SessionConversation, { taskId: 'lunar', tl, boot, worker: 'native-helper' }),
        ),
      ),
    );
    await flush();

    expect(host.querySelector('.composer')).toBeNull();
    expect(host.querySelector('[aria-label="原生子代理只读提示"]').textContent).toContain('@native-helper');
  });

  it('filters @mcp: exclusively, attaches via PUT /mcps with zero Composer chips, manages detach in RightCard, and guards busy inject', async () => {
    expect(normalizeMCPNames(['postgres-ro', 'orbit', 'orbit2916b2c1', 'chrome-devtools', 'postgres-ro'])).toEqual([
      'chrome-devtools',
      'postgres-ro',
    ]);
    expect(parseMCPNamesCSV('b, a, orbit, a')).toEqual(['a', 'b']);
    expect(formatMCPNamesCSV(['b', 'a'])).toBe('a,b');
    expect(toggleMCPName(['chrome-devtools'], 'postgres-ro')).toEqual(['chrome-devtools', 'postgres-ro']);
    expect(toggleMCPName(['chrome-devtools', 'postgres-ro'], 'chrome-devtools')).toEqual(['postgres-ro']);

    const tl0 = await mock.getTaskTimeline('lunar');
    qc.setQueryData(['task-timeline', 'lunar'], tl0);
    const updateMcpSpy = vi.spyOn(api, 'updateTaskMCPs');

    const renderSessionAndCard = async (tlState, machineId = 'hub-node') => {
      await act(async () =>
        root.render(
          h(
            QueryClientProvider,
            { client: qc },
            h(
              'div',
              null,
              h(Composer, {
                task: tlState.task,
                editing: null,
                onEditDone: () => {},
                runtimeConfig: tlState.runtimeConfig,
                machines: boot.machines,
                projects: boot.projects,
                machineId,
              }),
              h(RightCard, {
                tl: tlState,
                boot,
              }),
            ),
          ),
        ),
      );
      await flush();
    };

    // Machine without MCPs (mac-node) displays empty-catalog hint for @mcp:.
    await renderSessionAndCard(tl0, 'mac-node');
    expect(host.querySelector('aside.fcard')?.textContent).not.toContain('已挂载 MCP');
    const taNoMcp = host.querySelector('textarea');
    await setTextarea(taNoMcp, '@mcp:');
    expect(host.querySelector('.inline-ref-empty')?.textContent).toBe(
      '当前节点未配置可选 MCP（~/.config/hebi8-orbit/mcp.json）',
    );

    // Primary machine (hub-node) exposes availableMcps: bare @ shows "注入 MCP" alongside tasks; @mcp: filters exclusively to MCPs.
    await renderSessionAndCard(tl0, 'hub-node');
    const ta = host.querySelector('textarea');
    await setTextarea(ta, '@');
    const secTitles = [...host.querySelectorAll('.inline-ref-sec')].map((el) => el.textContent);
    expect(secTitles.some((t) => t.includes('注入 MCP'))).toBe(true);
    expect(secTitles.some((t) => t.includes('引用对话上下文'))).toBe(true);

    await setTextarea(ta, 'inspect @mcp:chr');
    const mcpOnlyItems = [...host.querySelectorAll('.inline-ref-menu .inline-ref-item')];
    expect(mcpOnlyItems).toHaveLength(1);
    expect(mcpOnlyItems[0].getAttribute('data-inline-ref-kind')).toBe('mcp');
    expect(mcpOnlyItems[0].getAttribute('data-mcp-name')).toBe('chrome-devtools');

    // Selecting @mcp:chrome-devtools strips token, calls updateTaskMCPs, adds ZERO chips in Composer, and appears in RightCard.
    await act(async () => mcpOnlyItems[0].click());
    await flush();
    expect(ta.value).toBe('inspect');
    expect(updateMcpSpy).toHaveBeenCalledWith('lunar', { mcps: ['chrome-devtools'] });
    expect(host.querySelector('.composer')?.textContent).not.toContain('chrome-devtools');

    const tl1 = await mock.getTaskTimeline('lunar');
    await renderSessionAndCard(tl1, 'hub-node');
    const card = host.querySelector('aside.fcard');
    expect(card.textContent).toContain('已挂载 MCP');
    expect(card.textContent).toContain('chrome-devtools');

    // Clicking × in RightCard detaches the MCP and hides the section when empty.
    const detachBtn = card.querySelector('[aria-label="卸载 MCP chrome-devtools"]');
    expect(detachBtn).not.toBeNull();
    await act(async () => detachBtn.click());
    await flush();
    expect(updateMcpSpy).toHaveBeenLastCalledWith('lunar', { mcps: [] });
    const tl2 = await mock.getTaskTimeline('lunar');
    await renderSessionAndCard(tl2, 'hub-node');
    expect(host.querySelector('aside.fcard')?.textContent).not.toContain('已挂载 MCP');

    // Busy session: attaching an MCP mid-turn disables canInjectInTurn (switches running send mode to queue).
    const busyTl = {
      ...tl0,
      annotations: [],
      runtimeConfig: { ...(tl0.runtimeConfig ?? {}), mcps: 'postgres-ro' },
      task: { ...tl0.task, taskId: 'busy-task', state: 'running', activeAttemptId: 'busy-a1', activeAttemptState: 'running' },
      attempts: [{ ...tl0.attempts[0], attemptId: 'busy-a1', taskId: 'busy-task', machineId: 'hub-node', state: 'running', mcps: [] }],
      pendingInputs: [],
    };
    composerDrafts.set('busy-task', { text: 'query users table', refIds: [] });
    await act(async () =>
      root.render(h(QueryClientProvider, { client: qc }, h(SessionConversation, { taskId: 'busy-task', tl: busyTl, boot }))),
    );
    await flush();
    expect(host.querySelector('.composer .running-send-main')?.getAttribute('data-running-send-mode')).toBe('queue');
  });

  it('holds pending @mcp: selections on NewThreadPage in .nt-ctx-right with zero Composer chips and sends config.mcps', async () => {
    composerDrafts.clear('new-thread');
    const createSpy = vi.spyOn(api, 'createTask');

    await act(async () =>
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(NewThreadPage, { boot, mode: 'chat', initialMachineId: 'hub-node' }),
        ),
      ),
    );
    await flush();

    const ta = host.querySelector('.composer textarea');
    await setTextarea(ta, 'check db @mcp:post');
    const opt = host.querySelector('.inline-ref-menu [data-mcp-name="postgres-ro"]');
    expect(opt).not.toBeNull();
    await act(async () => opt.click());
    await flush();

    expect(ta.value).toBe('check db');
    expect(host.querySelector('.composer')?.textContent).not.toContain('postgres-ro');
    const ctxRight = host.querySelector('.nt-ctx-right');
    expect(ctxRight?.textContent).toContain('@mcp:postgres-ro');
    expect(composerDrafts.get('new-thread').mcps).toEqual(['postgres-ro']);

    const sendBtn = host.querySelector('.composer .send-icon-btn');
    await act(async () => sendBtn.click());
    await flush();

    expect(createSpy).toHaveBeenCalledTimes(1);
    const [, req] = createSpy.mock.calls[0];
    expect(req.config?.mcps).toBe('postgres-ro');
    expect(composerDrafts.get('new-thread').mcps).toBeUndefined();
  });

  it('serializes delayed MCP PUTs across Composer and RightCard and blocks followup until settled', async () => {
    composerDrafts.clear('lunar');
    const tl0 = await mock.getTaskTimeline('lunar');
    const seeded = { ...tl0, annotations: [], runtimeConfig: {} };
    qc.setQueryData(['task-timeline', 'lunar'], seeded);

    const pendingPuts = [];
    const updateMcpSpy = vi.spyOn(api, 'updateTaskMCPs').mockImplementation((taskId, req) => {
      return new Promise((resolve, reject) => {
        pendingPuts.push({ taskId, req, resolve, reject });
      });
    });
    const followupSpy = vi.spyOn(api, 'followup');

    function ReactiveSessionHarness() {
      const { data: tl } = useQuery({
        queryKey: ['task-timeline', 'lunar'],
        queryFn: () => mock.getTaskTimeline('lunar'),
        initialData: seeded,
        staleTime: Infinity,
      });
      return h(
        'div',
        null,
        h(Composer, {
          task: tl.task,
          runtimeConfig: tl.runtimeConfig,
          projects: boot.projects,
          machines: boot.machines,
          machineId: 'hub-node',
          annotations: [],
          editing: null,
          onEditDone: () => {},
          onOpenReview: () => {},
        }),
        h(RightCard, { tl, boot }),
      );
    }

    await act(async () =>
      root.render(h(QueryClientProvider, { client: qc }, h(ReactiveSessionHarness))),
    );
    await flush();

    const ta = host.querySelector('.composer textarea');
    await setTextarea(ta, 'run audit @mcp:chr');
    const chrOpt = host.querySelector('.inline-ref-menu [data-mcp-name="chrome-devtools"]');
    expect(chrOpt).not.toBeNull();
    await act(async () => chrOpt.click());
    await flush();

    // PUT #1 is in-flight: runtimeConfig is NOT falsely mutated, Send is disabled, Enter cannot fire followup.
    expect(ta.value).toBe('run audit');
    expect(updateMcpSpy).toHaveBeenCalledTimes(1);
    expect(updateMcpSpy).toHaveBeenLastCalledWith('lunar', { mcps: ['chrome-devtools'] });
    expect(qc.getQueryData(['task-timeline', 'lunar'])?.runtimeConfig?.mcps).toBeUndefined();
    const sendBtn1 = host.querySelector('.composer .send-icon-btn');
    expect(sendBtn1?.disabled).toBe(true);
    await act(async () => {
      ta.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
    });
    await flush();
    expect(followupSpy).not.toHaveBeenCalled();

    // Queue a second MCP toggle while PUT #1 is still in-flight: must wait for PUT #1 before firing.
    await setTextarea(ta, 'run audit @mcp:post');
    const pgOpt = host.querySelector('.inline-ref-menu [data-mcp-name="postgres-ro"]');
    expect(pgOpt).not.toBeNull();
    await act(async () => pgOpt.click());
    await flush();
    expect(updateMcpSpy).toHaveBeenCalledTimes(1);

    // Resolve PUT #1 -> PUT #2 now fires with the cumulative confirmed list ['chrome-devtools', 'postgres-ro'].
    const res1 = await mock.updateTaskMCPs('lunar', { mcps: ['chrome-devtools'] });
    await act(async () => {
      pendingPuts[0].resolve(res1);
    });
    await flush();

    expect(updateMcpSpy).toHaveBeenCalledTimes(2);
    expect(updateMcpSpy).toHaveBeenLastCalledWith('lunar', { mcps: ['chrome-devtools', 'postgres-ro'] });
    expect(host.querySelector('.composer .send-icon-btn')?.disabled).toBe(true);
    expect(host.querySelector('aside.fcard [aria-label="卸载 MCP chrome-devtools"]')?.disabled).toBe(true);

    // Resolve PUT #2 -> both MCPs appear in RightCard and Send re-enables.
    const res2 = await mock.updateTaskMCPs('lunar', { mcps: ['chrome-devtools', 'postgres-ro'] });
    await act(async () => {
      pendingPuts[1].resolve(res2);
    });
    await flush();

    const card = host.querySelector('aside.fcard');
    expect(card?.textContent).toContain('chrome-devtools');
    expect(card?.textContent).toContain('postgres-ro');
    expect(host.querySelector('.composer .send-icon-btn')?.disabled).toBe(false);

    // Detaching from RightCard with a delayed PUT also blocks Composer followup until settled.
    const detachBtn = card.querySelector('[aria-label="卸载 MCP chrome-devtools"]');
    expect(detachBtn?.disabled).toBe(false);
    await act(async () => detachBtn.click());
    await flush();

    expect(updateMcpSpy).toHaveBeenCalledTimes(3);
    expect(updateMcpSpy).toHaveBeenLastCalledWith('lunar', { mcps: ['postgres-ro'] });
    expect(host.querySelector('.composer .send-icon-btn')?.disabled).toBe(true);
    await act(async () => {
      ta.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
    });
    await flush();
    expect(followupSpy).not.toHaveBeenCalled();

    // Resolve PUT #3 -> RightCard shows only postgres-ro and Send now fires followup cleanly.
    const res3 = await mock.updateTaskMCPs('lunar', { mcps: ['postgres-ro'] });
    await act(async () => {
      pendingPuts[2].resolve(res3);
    });
    await flush();

    expect(host.querySelector('aside.fcard')?.textContent).not.toContain('chrome-devtools');
    expect(host.querySelector('aside.fcard')?.textContent).toContain('postgres-ro');
    const sendBtnReady = host.querySelector('.composer .send-icon-btn');
    expect(sendBtnReady?.disabled).toBe(false);
    await act(async () => sendBtnReady.click());
    await flush();
    expect(followupSpy).toHaveBeenCalledTimes(1);
  });

  it('auto-grows StandaloneComposer (/new) textarea within bounds and fetches fresh timeline to inject busy Hebi8 even with stale idle cache', async () => {
    composerDrafts.clear('new-thread');

    const hebi8Main = await mock.getHebi8Main();
    const baseTl = await mock.getTaskTimeline(hebi8Main.task.taskId);
    const staleIdleTask = {
      ...hebi8Main.task,
      state: 'done',
      activeAttemptId: undefined,
      activeAttemptState: undefined,
      preferredAdapter: 'agy',
    };
    const staleIdleTl = {
      ...baseTl,
      task: staleIdleTask,
      attempts: [],
      runtimeConfig: {},
    };
    const busyHebi8Task = {
      ...hebi8Main.task,
      state: 'running',
      activeAttemptId: 'h8-busy-1',
      activeAttemptState: 'running',
      preferredAdapter: 'agy',
    };
    const busyHebi8Tl = {
      ...baseTl,
      task: busyHebi8Task,
      runtimeConfig: { model: 'gemini-4-carbon', thought_level: 'high', mode: 'auto' },
      attempts: [
        {
          attemptId: 'h8-busy-1',
          taskId: busyHebi8Task.taskId,
          projectId: '_pa',
          attemptNo: 1,
          machineId: 'hub-node',
          adapter: 'agy',
          triggerKind: 'initial',
          initiatorActorKind: 'human',
          promptText: 'Running check',
          state: 'running',
          startedAt: Date.now() - 1000,
        },
      ],
    };
    // Seed BOTH caches with stale idle state while the live timeline endpoint reports Hebi8 is busy.
    qc.setQueryData(['hebi8-main'], { ...hebi8Main, task: staleIdleTask });
    qc.setQueryData(['task-timeline', busyHebi8Task.taskId], staleIdleTl);
    const getTlSpy = vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(busyHebi8Tl);
    const followupSpy = vi.spyOn(api, 'followup').mockResolvedValue({
      input: {
        inputId: 'inp_h8_1',
        taskId: busyHebi8Task.taskId,
        mode: 'inject',
        text: 'line 1\nline 2\nline 3\nline 4\nline 5',
        createdAt: Date.now(),
      },
      dispatched: false,
      injected: true,
    });

    await act(async () =>
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(NewThreadPage, { boot, mode: 'pa', initialMachineId: 'hub-node', initialAdapter: 'agy' }),
        ),
      ),
    );
    await flush();

    const ta = host.querySelector('.composer textarea');
    expect(ta).not.toBeNull();
    Object.defineProperty(ta, 'scrollHeight', { configurable: true, get: () => 40 });
    await setTextarea(ta, 'short');
    expect(ta.style.height).toBe('96px');

    Object.defineProperty(ta, 'scrollHeight', { configurable: true, get: () => 180 });
    await setTextarea(ta, 'line 1\nline 2\nline 3\nline 4\nline 5');
    expect(ta.style.height).toBe('180px');

    Object.defineProperty(ta, 'scrollHeight', { configurable: true, get: () => 340 });
    await setTextarea(ta, 'line 1\nline 2\nline 3\nline 4\nline 5\nline 6\nline 7\nline 8');
    expect(ta.style.height).toBe('220px');

    // Submit text to live-busy Hebi8 despite stale idle cache -> refreshes timeline and injects without unchanged runtime.
    const sendBtn = host.querySelector('.composer .send-icon-btn');
    expect(sendBtn?.disabled).toBe(false);
    await act(async () => sendBtn.click());
    await flush();

    expect(getTlSpy).toHaveBeenCalledWith(busyHebi8Task.taskId);
    expect(followupSpy).toHaveBeenCalledTimes(1);
    const [calledTaskId, calledPayload] = followupSpy.mock.calls[0];
    expect(calledTaskId).toBe(busyHebi8Task.taskId);
    expect(calledPayload.mode).toBe('inject');
    expect(calledPayload.machineId).toBeUndefined();
    expect(calledPayload.adapter).toBeUndefined();
    expect(calledPayload.config).toBeUndefined();
    expect(calledPayload.explicitFullPermission).toBeUndefined();

    // Changing runtime (e.g., switching to codex while live Hebi8 runs agy) queues with explicit adapter override.
    followupSpy.mockClear();
    await act(async () =>
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(NewThreadPage, { key: 'pa-codex', boot, mode: 'pa', initialMachineId: 'hub-node', initialAdapter: 'codex' }),
        ),
      ),
    );
    await flush();
    const taCodex = host.querySelector('.composer textarea');
    await setTextarea(taCodex, 'switch adapter on next turn');
    await act(async () => host.querySelector('.composer .send-icon-btn').click());
    await flush();

    expect(followupSpy).toHaveBeenCalledTimes(1);
    expect(followupSpy.mock.calls[0][1]).toMatchObject({
      mode: 'queue',
      adapter: 'codex',
    });
  });

  it('renders time and sent receipt tick on attachment-only pending QueueBubbles items', async () => {
    const createdAt = Date.UTC(2026, 11, 28, 8, 15, 0);
    const items = [
      {
        inputId: 'inp_media_q1',
        taskId: 'lunar',
        body: '',
        position: 0,
        createdAt,
        payload: {
          mode: 'queue',
          attachments: [
            { sha256: '1'.repeat(64), name: 'first.png', mimeType: 'image/png', sizeBytes: 1200 },
            { sha256: '2'.repeat(64), name: 'second.png', mimeType: 'image/png', sizeBytes: 1800 },
          ],
        },
      },
    ];
    await act(async () =>
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(QueueBubbles, {
            taskId: 'lunar',
            items,
            displayOnly: false,
            busy: true,
            editingId: null,
            onEdit: () => {},
          }),
        ),
      ),
    );
    await flush();

    const qb = host.querySelector('.qb[data-pending-input-id="inp_media_q1"]');
    expect(qb).not.toBeNull();
    expect(qb.querySelector('.bub')).toBeNull();
    expect(qb.querySelector('.prompt-media-images.is-grid')).not.toBeNull();
    expect(qb.querySelectorAll('.prompt-media-thumb-btn')).toHaveLength(2);
    const mediaMeta = qb.querySelector('.umeta.is-media-only-meta');
    expect(mediaMeta).not.toBeNull();
    expect(mediaMeta.querySelector('.umeta-time')?.textContent).toBe(hhmm(createdAt));
    expect(mediaMeta.querySelector('[data-read-receipt="sent"]')).not.toBeNull();
  });

  it('preserves long review-point excerpts and >12 staged review points without silent truncation or eviction', () => {
    reviewPointsStore.resetForTests();
    const tid = 'tsk_rp_full';
    const longExcerpt = '这是一段超长划词正文'.repeat(49) + 'Z'; // 491 chars
    expect(longExcerpt.length).toBe(491);
    reviewPointsStore.add(tid, { sourceEventId: 'ev_long', excerpt: longExcerpt });
    for (let i = 1; i <= 15; i++) {
      reviewPointsStore.add(tid, { sourceEventId: `ev_${i}`, excerpt: `要点条目 #${i}` });
    }
    const staged = reviewPointsStore.getStaged(tid);
    expect(staged).toHaveLength(16);
    expect(staged[0].excerpt).toBe(longExcerpt);
    expect(staged[0].excerpt.length).toBe(491);
    expect(staged[15]).toMatchObject({ sourceEventId: 'ev_15', excerpt: '要点条目 #15' });

    const block = formatReviewPointsBlock(staged);
    expect(block).toContain(`> ${longExcerpt} (ref: ev_long)`);
    expect(block).toContain('> 要点条目 #15 (ref: ev_15)');
    reviewPointsStore.resetForTests();
  });
});
