// @vitest-environment happy-dom
import { act, createElement, useRef, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import {
  VoiceInputButton,
  insertTranscriptAtSelection,
} from '../src/session/VoiceInputButton';
import { SettingsGeneralSection } from '../src/pages/settings/SettingsGeneralSection';
import {
  ORBIT_LOCALE_KEY,
  useWorkbenchStore as store,
} from '../src/store/useWorkbenchStore';

let host, root;
globalThis.IS_REACT_ACT_ENVIRONMENT = true;

beforeEach(() => {
  localStorage.clear();
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  store.setState({ toast: null, orbitLocale: 'zh-CN' });
  document.documentElement.lang = 'zh-CN';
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
  expect(rec.lang).toBe('zh-CN');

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

test('VoiceInputButton binds rec.lang to orbitLocale instead of navigator.language and restarts live on locale cycle', async () => {
  vi.spyOn(navigator, 'language', 'get').mockReturnValue('en-US');
  const recs = [createFakeRecognition(), createFakeRecognition(), createFakeRecognition()];
  let idx = 0;

  await act(async () => {
    root.render(createElement(Harness, { initial: '草稿：', recognitionFactory: () => recs[idx++] }));
  });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  expect(recs[0].lang).toBe('zh-CN');

  await act(async () => {
    recs[0].onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: '你好' } }] });
  });
  expect(host.querySelector('textarea').value).toBe('草稿：你好');

  const langBtn = host.querySelector('button.voice-bar-btn.is-lang');
  expect(langBtn.textContent).toBe('中文');

  // Cycle zh-CN -> ja-JP mid-dictation: aborts old recognition and starts new one at current cursor
  await act(async () => langBtn.click());
  expect(recs[0].abort).toHaveBeenCalledTimes(1);
  expect(recs[1].start).toHaveBeenCalledTimes(1);
  expect(recs[1].lang).toBe('ja-JP');
  expect(store.getState().orbitLocale).toBe('ja-JP');
  expect(localStorage.getItem(ORBIT_LOCALE_KEY)).toBe('ja-JP');
  expect(document.documentElement.lang).toBe('ja-JP');
  expect(langBtn.textContent).toBe('日本語');

  await act(async () => {
    recs[1].onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: '世界' } }] });
  });
  expect(host.querySelector('textarea').value).toBe('草稿：你好世界');

  // Cycle ja-JP -> en-US
  await act(async () => langBtn.click());
  expect(recs[1].abort).toHaveBeenCalledTimes(1);
  expect(recs[2].start).toHaveBeenCalledTimes(1);
  expect(recs[2].lang).toBe('en-US');
  expect(langBtn.textContent).toBe('EN');

  await act(async () => {
    recs[2].onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: 'hello' } }] });
  });
  expect(host.querySelector('textarea').value).toBe('草稿：你好世界hello');

  // Cancel restores the original draft from before dictation started
  await act(async () => host.querySelector('button[aria-label="取消听写"]').click());
  expect(recs[2].abort).toHaveBeenCalledTimes(1);
  expect(host.querySelector('textarea').value).toBe('草稿：');
});

test('SettingsGeneralSection switches orbitLocale and syncs document lang and localStorage', async () => {
  await act(async () => {
    root.render(
      createElement(SettingsGeneralSection, {
        workspaceName: 'Orbit',
        discoveryId: '',
        inDesktop: false,
        hasCurrentClient: false,
        onRefreshAll: () => {},
        onCopyValue: () => {},
      }),
    );
  });

  const group = host.querySelector('[role="group"][aria-label="语言与语音"]');
  expect(group).not.toBeNull();
  const buttons = [...group.querySelectorAll('button')];
  expect(buttons.map((b) => b.textContent)).toEqual(['简体中文', '日本語', 'English']);
  expect(buttons[0].getAttribute('aria-pressed')).toBe('true');

  await act(async () => buttons[2].click());
  expect(store.getState().orbitLocale).toBe('en-US');
  expect(localStorage.getItem(ORBIT_LOCALE_KEY)).toBe('en-US');
  expect(document.documentElement.lang).toBe('en-US');
  expect(buttons[2].getAttribute('aria-pressed')).toBe('true');
});

test('VoiceInputButton preserves unconsumed selection when switching locale before first transcript', async () => {
  const recs = [createFakeRecognition(), createFakeRecognition()];
  let idx = 0;
  await act(async () => {
    root.render(createElement(Harness, { initial: '甲旧乙', recognitionFactory: () => recs[idx++] }));
  });
  const ta = host.querySelector('textarea');
  ta.setSelectionRange(1, 2); // select "旧"
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => host.querySelector('button.voice-bar-btn.is-lang').click());
  expect(recs[0].abort).toHaveBeenCalledTimes(1);
  expect(recs[1].lang).toBe('ja-JP');
  await act(async () => {
    recs[1].onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: '新' } }] });
  });
  expect(ta.value).toBe('甲新乙');
});

test('VoiceInputButton rebases cancel snapshot after manual edit and restarts on cross-tab locale sync', async () => {
  const recs = [createFakeRecognition(), createFakeRecognition()];
  let idx = 0;
  await act(async () => {
    root.render(createElement(Harness, { initial: '初始', scopeKey: 't2', recognitionFactory: () => recs[idx++] }));
  });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => {
    recs[0].onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: '语音' } }] });
  });
  const ta = host.querySelector('textarea');
  expect(ta.value).toBe('初始语音');
  // Simulate user manual edit via React controlled onChange
  const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
  await act(async () => {
    setter.call(ta, '初始语音手改');
    ta.dispatchEvent(new Event('input', { bubbles: true }));
  });
  expect(ta.value).toBe('初始语音手改');
  // External / cross-tab locale update triggers live restart too
  await act(async () => {
    window.dispatchEvent(new StorageEvent('storage', { key: ORBIT_LOCALE_KEY, newValue: 'en-US' }));
  });
  expect(recs[0].abort).toHaveBeenCalledTimes(1);
  expect(recs[1].start).toHaveBeenCalledTimes(1);
  expect(recs[1].lang).toBe('en-US');
  expect(host.querySelector('button.voice-bar-btn.is-lang').textContent).toBe('EN');

  await act(async () => {
    recs[1].onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: 'ok' } }] });
  });
  expect(ta.value).toBe('初始语音手改ok');
  // Canceling restores the manual-edit baseline, not the pre-manual-edit text
  await act(async () => host.querySelector('button[aria-label="取消听写"]').click());
  expect(ta.value).toBe('初始语音手改');
});
