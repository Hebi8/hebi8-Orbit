// @vitest-environment happy-dom
import { act, createElement, useRef, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import {
  VoiceInputButton,
  insertTranscriptAtSelection,
} from '../src/session/VoiceInputButton';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';

let host, root;
globalThis.IS_REACT_ACT_ENVIRONMENT = true;

beforeEach(() => {
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  store.setState({ toast: null });
});

afterEach(async () => {
  await act(async () => root.unmount());
  host.remove();
  delete window.SpeechRecognition;
  delete window.webkitSpeechRecognition;
  vi.restoreAllMocks();
});

function createFakeRecognition() {
  return {
    continuous: false,
    interimResults: false,
    lang: '',
    onresult: null,
    onerror: null,
    onend: null,
    start: vi.fn(),
    stop: vi.fn(),
    abort: vi.fn(),
  };
}

function Harness({ initial = '', scopeKey = 't1', disabled = false, recognitionFactory }) {
  const [val, setVal] = useState(initial);
  const taRef = useRef(null);
  return createElement(
    'div',
    null,
    createElement('textarea', {
      ref: taRef,
      value: val,
      onChange: (e) => setVal(e.target.value),
    }),
    createElement(VoiceInputButton, {
      key: scopeKey,
      value: val,
      onChange: setVal,
      textareaRef: taRef,
      disabled,
      recognitionFactory,
    }),
  );
}

test('insertTranscriptAtSelection preserves ASCII word spacing and cursor position', () => {
  expect(insertTranscriptAtSelection('', '你好世界', 0, 0)).toEqual({ value: '你好世界', cursor: 4 });
  expect(insertTranscriptAtSelection('请检查', '构建日志', 3, 3)).toEqual({ value: '请检查构建日志', cursor: 7 });
  expect(insertTranscriptAtSelection('hello', 'world', 5, 5)).toEqual({ value: 'hello world', cursor: 11 });
  expect(insertTranscriptAtSelection('abcxyz', '123', 3, 3)).toEqual({ value: 'abc 123 xyz', cursor: 7 });
});

test('VoiceInputButton hides gracefully when SpeechRecognition is unavailable', async () => {
  await act(async () => {
    root.render(createElement(Harness, { initial: '' }));
  });
  expect(host.querySelector('button[aria-label="语音输入"]')).toBeNull();
});

test('VoiceInputButton streams interim and final results into draft at cursor without auto-sending', async () => {
  const rec = createFakeRecognition();
  await act(async () => {
    root.render(createElement(Harness, { initial: 'hello world', recognitionFactory: () => rec }));
  });
  const ta = host.querySelector('textarea');
  ta.setSelectionRange(5, 5);

  const btn = host.querySelector('button[aria-label="语音输入"]');
  await act(async () => btn.click());

  expect(rec.start).toHaveBeenCalledTimes(1);
  expect(rec.continuous).toBe(true);
  expect(rec.interimResults).toBe(true);
  expect(rec.lang).toBeTruthy();

  await act(async () => {
    rec.onresult({ results: [{ isFinal: false, length: 1, 0: { transcript: 'Orbit' } }] });
  });
  expect(ta.value).toBe('hello Orbit world');

  await act(async () => {
    rec.onresult({
      results: [
        { isFinal: true, length: 1, 0: { transcript: 'Orbit' } },
        { isFinal: false, length: 1, 0: { transcript: '测试' } },
      ],
    });
  });
  expect(ta.value).toBe('hello Orbit测试 world');

  const doneBtn = host.querySelector('button[aria-label="完成听写"]');
  await act(async () => doneBtn.click());
  expect(rec.stop).toHaveBeenCalledTimes(1);
  // WebKit flushes trailing final result after stop() and before onend; verify it is preserved.
  await act(async () => {
    rec.onresult?.({
      results: [
        { isFinal: true, length: 1, 0: { transcript: 'Orbit' } },
        { isFinal: true, length: 1, 0: { transcript: '测试完成' } },
      ],
    });
    rec.onend?.();
  });
  expect(ta.value).toBe('hello Orbit测试完成 world');
  expect(host.querySelector('.voice-bar')).toBeNull();
});

test('VoiceInputButton cancel restores original draft and unmount or session switch aborts recognition', async () => {
  const rec1 = createFakeRecognition();
  await act(async () => {
    root.render(createElement(Harness, { initial: '原草稿', scopeKey: 't1', recognitionFactory: () => rec1 }));
  });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => {
    rec1.onresult({ results: [{ isFinal: false, length: 1, 0: { transcript: '临时内容' } }] });
  });
  expect(host.querySelector('textarea').value).toBe('原草稿临时内容');

  await act(async () => {
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
  });
  expect(rec1.abort).toHaveBeenCalledTimes(1);
  expect(host.querySelector('textarea').value).toBe('原草稿');

  const rec2 = createFakeRecognition();
  await act(async () => {
    root.render(createElement(Harness, { initial: '会话一', scopeKey: 't1', recognitionFactory: () => rec2 }));
  });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => {
    root.render(createElement(Harness, { initial: '会话二', scopeKey: 't2', recognitionFactory: () => rec2 }));
  });
  expect(rec2.abort).toHaveBeenCalledTimes(1);
});

test('VoiceInputButton surfaces permission error toast and resets cleanly', async () => {
  const rec = createFakeRecognition();
  await act(async () => {
    root.render(createElement(Harness, { initial: '', recognitionFactory: () => rec }));
  });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => rec.onerror({ error: 'not-allowed' }));
  expect(rec.abort).toHaveBeenCalledTimes(1);
  expect(host.querySelector('.voice-bar')).toBeNull();
  expect(store.getState().toast?.text).toContain('系统听写');
});
