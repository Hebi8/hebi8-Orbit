// @vitest-environment happy-dom
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { api } from '../src/lib/api';
import { composerDrafts } from '../src/lib/drafts';
import {
  detectInlineRefTrigger,
  memberMentionToken,
  parseBoardMention,
  replaceInlineMemberMention,
  stripInlineRefToken,
} from '../src/lib/inlineRefTrigger';
import { mergePromptAttachments, sha256FallbackHex } from '../src/lib/mediaUpload';
import { createPreviewApi } from '../src/preview/api';
import { Composer } from '../src/session/Composer';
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
  composerDrafts.clear('lunar:w:reviewer-1');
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

describe('media upload helpers, inline ref parsing, board mentions, and draft isolation', () => {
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

  it('parses @ and /ref triggers, board mentions, and keeps worker sub-view drafts isolated', () => {
    expect(detectInlineRefTrigger('check @orb', 10)).toEqual({ kind: 'at', start: 6, end: 10, query: 'orb' });
    expect(detectInlineRefTrigger('mail user@example.com', 21)).toBeNull();
    expect(detectInlineRefTrigger('see /ref lunar', 14)).toEqual({ kind: 'slash-ref', start: 4, end: 14, query: 'lunar' });
    expect(stripInlineRefToken('hello @orb world', 6, 10)).toEqual({ text: 'hello world', caret: 6 });
    expect(replaceInlineMemberMention('hi @wor', 3, 7, 'worker-1')).toEqual({ text: 'hi @worker-1 ', caret: 13 });

    const members = [
      { taskId: 't1', projectId: 'p1', memberName: '中文审阅员', workerTaskId: 'tsk_cn', state: 'waiting', lastConsumedSeq: 0, updatedAt: 1 },
      { taskId: 't1', projectId: 'p1', memberName: 'feat: spaced title', workerTaskId: 'tsk_spaced', state: 'working', lastConsumedSeq: 0, updatedAt: 1 },
    ];
    expect(memberMentionToken(members[0], members)).toBe('中文审阅员');
    expect(memberMentionToken(members[1], members)).toBe('tsk_spaced');
    expect(parseBoardMention('@中文审阅员 请核查', members)).toEqual({ kind: 'match', target: 'tsk_cn', body: '请核查' });
    expect(parseBoardMention('@tsk_spaced check', members)).toEqual({ kind: 'match', target: 'tsk_spaced', body: 'check' });
    expect(parseBoardMention('@types/react build error', members)).toBeNull();

    // Parent task draft and worker sub-view draft occupy independent keys.
    const parentAtt = { sha256: 'a'.repeat(64), name: 'keep.png', mimeType: 'image/png', sizeBytes: 12 };
    composerDrafts.set('lunar', { text: '', refIds: ['tsk_ref_1'], attachments: [parentAtt] });
    composerDrafts.set('lunar:w:reviewer-1', { text: 'board note', refIds: [] });
    composerDrafts.clear('lunar:w:reviewer-1');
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
            members: [],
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
    expect(chips.textContent).toContain('shot.png');
    expect(chips.textContent).toContain('notes.pdf');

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

    expect(host.querySelector('.it.u .prompt-media-thumb-btn')).not.toBeNull();
    expect(host.querySelector('.qb .prompt-media-thumb-btn')).not.toBeNull();

    const sendBtn = host.querySelector('.composer .running-send-main');
    expect(sendBtn.getAttribute('data-running-send-mode')).toBe('queue');
    await act(async () => sendBtn.click());
    await flush();
    expect(followupSpy.mock.calls[0][1].mode).toBe('queue');
  });

  it('opens @ (board members first, then tasks) and /ref menus, toggles refIds, and intercepts Enter on empty /ref matches', async () => {
    const tl = await mock.getTaskTimeline('lunar');
    const followupSpy = vi.spyOn(api, 'followup');
    const members = [{
      taskId: tl.task.taskId, projectId: tl.task.projectId, memberName: 'reviewer-1',
      state: 'working', lastConsumedSeq: 0, role: 'reviewer', updatedAt: Date.now(),
    }];

    await act(async () =>
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(Composer, {
            task: tl.task, members, editing: null, onEditDone: () => {},
            machines: boot.machines, projects: boot.projects, machineId: 'mac-node',
          }),
        ),
      ),
    );
    await flush();

    const ta = host.querySelector('textarea');
    await setTextarea(ta, '@');
    const opts = [...host.querySelectorAll('.inline-ref-menu .inline-ref-item')];
    expect(opts[0].textContent).toContain('@reviewer-1');
    await act(async () => opts.find((el) => !el.textContent.includes('@reviewer-1')).click());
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
});
