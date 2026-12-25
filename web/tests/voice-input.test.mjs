// @vitest-environment happy-dom
import { act, createElement, useRef, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import {
  VoiceInputButton,
  insertTranscriptAtSelection,
} from '../src/session/VoiceInputButton';
import {
  mergeWebkitResultSegments,
  voiceDictationController,
} from '../src/lib/voiceDictation';
import { composerDrafts } from '../src/lib/drafts';
import { api } from '../src/lib/api';
import { SettingsGeneralSection } from '../src/pages/settings/SettingsGeneralSection';
import {
  ORBIT_LOCALE_KEY,
  useWorkbenchStore as store,
} from '../src/store/useWorkbenchStore';

let host, root;
globalThis.IS_REACT_ACT_ENVIRONMENT = true;

beforeEach(() => {
  localStorage.clear();
  voiceDictationController.resetForTests();
  composerDrafts.clear('task-a');
  composerDrafts.clear('task-b');
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  store.setState({ toast: null, orbitLocale: 'zh-CN', voiceSettings: null });
  document.documentElement.lang = 'zh-CN';
});

afterEach(async () => {
  voiceDictationController.resetForTests();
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

function Harness({
  initial = '',
  scopeKey = 't1',
  persistentDraftKey,
  disabled = false,
  recognitionFactory,
}) {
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
      scopeKey,
      persistentDraftKey,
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

test('VoiceInputButton WebKit multi-segment partial finalization never drops trailing unfinalized segment', async () => {
  const rec = createFakeRecognition();
  await act(async () => {
    root.render(createElement(Harness, { initial: '', recognitionFactory: () => rec }));
  });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());

  // Segment 0 finalized and segment 1 is still interim.
  await act(async () => {
    rec.onresult({
      results: [
        { isFinal: false, length: 1, 0: { transcript: '第一句' } },
        { isFinal: false, length: 1, 0: { transcript: '末尾未定稿' } },
      ],
    });
  });
  expect(host.querySelector('textarea').value).toBe('第一句末尾未定稿');

  // On stop, WebKit emits partial update revising segment 0 punctuation while omitting index 1.
  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  await act(async () => {
    rec.onresult({
      results: [{ isFinal: true, length: 1, 0: { transcript: '第一句，' } }],
    });
    rec.onend();
  });
  expect(host.querySelector('textarea').value).toBe('第一句，末尾未定稿');
});

test('VoiceInputButton cancel restores original draft and ephemeral unmount aborts recognition', async () => {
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

test('VoiceInputButton survives session switch with persistentDraftKey and disabled loading states without dropping mic', async () => {
  const rec = createFakeRecognition();
  composerDrafts.set('task-a', { text: '草稿A：', refIds: [] });

  await act(async () => {
    root.render(
      createElement(Harness, {
        key: 'task-a:draft',
        initial: '草稿A：',
        scopeKey: 'task-a:draft',
        persistentDraftKey: 'task-a',
        recognitionFactory: () => rec,
      }),
    );
  });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());

  // Flip disabled=true (e.g. timeline reload): must NOT abort active dictation.
  await act(async () => {
    root.render(
      createElement(Harness, {
        key: 'task-a:draft',
        initial: '草稿A：',
        scopeKey: 'task-a:draft',
        persistentDraftKey: 'task-a',
        disabled: true,
        recognitionFactory: () => rec,
      }),
    );
  });
  expect(rec.abort).not.toHaveBeenCalled();

  // Switch to another session (unmounting task-a): dictation stays alive and writes to composerDrafts['task-a'].
  await act(async () => {
    root.render(
      createElement(Harness, {
        key: 'task-b:draft',
        initial: '会话B',
        scopeKey: 'task-b:draft',
        persistentDraftKey: 'task-b',
        recognitionFactory: () => createFakeRecognition(),
      }),
    );
  });
  expect(rec.abort).not.toHaveBeenCalled();

  await act(async () => {
    rec.onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: '后台跨会话写入' } }] });
  });
  expect(composerDrafts.get('task-a').text).toBe('草稿A：后台跨会话写入');
  expect(host.querySelector('textarea').value).toBe('会话B');
});

test('VoiceInputButton enters starting phase first, allows cancel during startup, and handles consecutive NDJSON frames without drops', async () => {
  let capturedOnEvent = null;
  const cancelSpy = vi.fn(async () => {});
  const stopSpy = vi.fn(async () => {
    capturedOnEvent?.({ type: 'transcript', text: '第二帧终稿', isFinal: true });
    capturedOnEvent?.({ type: 'ended' });
  });

  voiceDictationController.setTestHooks({
    desktopSpeechProbe: async () => ({
      available: true,
      engine: 'apple_native',
      supportsContextualStrings: true,
      platform: 'darwin',
    }),
    desktopSpeechStarter: async ({ onEvent }) => {
      capturedOnEvent = onEvent;
      return { sessionId: 'sp_1', stop: stopSpy, cancel: cancelSpy };
    },
  });

  await act(async () => {
    root.render(createElement(Harness, { initial: '前文：', scopeKey: 'desk-1' }));
  });
  await act(async () => {
    await Promise.resolve();
  });

  // Click mic -> stays in 'starting' with spinner until 'listening' event arrives.
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  expect(host.querySelector('.voice-bar')?.getAttribute('data-voice-phase')).toBe('starting');
  expect(host.querySelector('.voice-rec-dot')).toBeNull();
  expect(host.textContent).toContain('正在准备麦克风');

  // Cancel during 'starting' aborts cleanly without ever entering 'listening'.
  await act(async () => host.querySelector('button[aria-label="取消听写"]').click());
  expect(cancelSpy).toHaveBeenCalledTimes(1);
  expect(host.querySelector('.voice-bar')).toBeNull();

  // Start again, receive 'listening', then two synchronous transcript frames in the same tick.
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => {
    capturedOnEvent({ type: 'listening', engine: 'apple_native' });
  });
  expect(host.querySelector('.voice-bar')?.getAttribute('data-voice-phase')).toBe('listening');
  expect(host.querySelector('.voice-rec-dot')).not.toBeNull();

  await act(async () => {
    // Emit transcript -> level (re-rendering VoiceInputButton) -> transcript synchronously before parent flushes!
    capturedOnEvent({ type: 'transcript', text: '第一帧', isFinal: false });
    capturedOnEvent({ type: 'level', rms: 0.65 });
    capturedOnEvent({ type: 'transcript', text: '第一帧加第二帧', isFinal: false });
  });
  expect(host.querySelector('textarea').value).toBe('前文：第一帧加第二帧');

  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  expect(stopSpy).toHaveBeenCalledTimes(1);
  expect(host.querySelector('textarea').value).toBe('前文：第二帧终稿');
});

test('VoiceInputButton uses network-wide hubNativeAvailable WAV fallback and unified Polish for native & external', async () => {
  const transcribeSpy = vi.fn(async (_blob, opts) => ({
    text: opts.provider === 'native' ? '原生黑笔8' : '外置黑笔8',
  }));
  const polishSpy = vi.fn(async ({ text }) => ({
    text: text.replace('黑笔8', 'Hebi8'),
  }));
  const recorderStopSpy = vi.fn(async () => ({
    blob: new Blob([new Uint8Array([1, 2, 3])], { type: 'audio/wav' }),
    durationMs: 400,
    usedBareFallback: false,
    sampleCount: 6400,
  }));

  voiceDictationController.setTestHooks({
    hasRecorderSupport: () => true,
    audioRecorderFactory: async () => ({
      stop: recorderStopSpy,
      cancel: vi.fn(),
      isUsedBareFallback: () => false,
    }),
    transcribeAudio: transcribeSpy,
    polishAudioText: polishSpy,
  });

  // 1. Native provider with NO WebKit SpeechRecognition & NO desktop native, but hubNativeAvailable=true + polishEnabled=true.
  store.setState({
    voiceSettings: {
      provider: 'native',
      hubNativeAvailable: true,
      hasApiKey: false,
      polishEnabled: true,
      polishEndpointUrl: 'http://127.0.0.1:11434/v1/chat/completions',
    },
  });

  await act(async () => {
    root.render(createElement(Harness, { key: 'hub-wav', initial: '测试 ', scopeKey: 'hub-wav' }));
  });
  expect(host.querySelector('button[aria-label="语音输入"]')).not.toBeNull();

  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  expect(host.querySelector('.voice-bar')?.getAttribute('data-voice-phase')).toBe('listening');

  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  expect(transcribeSpy).toHaveBeenCalledTimes(1);
  expect(transcribeSpy.mock.calls[0][1].provider).toBe('native');
  expect(polishSpy).toHaveBeenCalledTimes(1);
  expect(host.querySelector('textarea').value).toBe('测试 原生Hebi8');

  // 2. Native WebKit dictation also runs unified Polish; if Polish fails, original transcript is preserved.
  polishSpy.mockRejectedValueOnce(new Error('polish offline'));
  const rec = createFakeRecognition();
  await act(async () => {
    root.render(createElement(Harness, { key: 'webkit-polish', initial: '', scopeKey: 'webkit-polish', recognitionFactory: () => rec }));
  });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => {
    rec.onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: '保留原始文本' } }] });
  });
  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  await act(async () => {
    rec.onend();
  });
  expect(host.querySelector('textarea').value).toBe('保留原始文本');
  expect(store.getState().toast?.text).toContain('已保留原文');

  // 3. External provider routes to external transcribe + unified Polish.
  polishSpy.mockResolvedValueOnce({ text: '外置Hebi8' });
  store.setState({
    voiceSettings: {
      provider: 'external',
      hubNativeAvailable: false,
      endpointUrl: 'http://127.0.0.1:8000',
      hasApiKey: true,
      polishEnabled: true,
    },
  });
  await act(async () => {
    root.render(createElement(Harness, { key: 'ext-wav', initial: '', scopeKey: 'ext-wav' }));
  });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  expect(transcribeSpy).toHaveBeenCalledTimes(2);
  expect(transcribeSpy.mock.calls[1][1].provider).toBe('external');
  expect(host.querySelector('textarea').value).toBe('外置Hebi8');
});

test('VoiceInputButton in ?preview=1 mode simulates dictation purely in-memory with zero external calls', async () => {
  const fetchSpy = vi.spyOn(globalThis, 'fetch');
  const gumSpy = vi.fn();
  Object.defineProperty(navigator, 'mediaDevices', {
    configurable: true,
    value: { getUserMedia: gumSpy },
  });
  voiceDictationController.setTestHooks({ previewMode: true, previewDelayMs: 0 });

  await act(async () => {
    root.render(createElement(Harness, { initial: '', scopeKey: 'preview-1' }));
  });
  expect(host.querySelector('button[aria-label="语音输入"]')).not.toBeNull();
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => {
    await new Promise((r) => setTimeout(r, 10));
  });
  expect(host.querySelector('textarea').value).toContain('hebi8-Orbit');
  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  expect(fetchSpy).not.toHaveBeenCalled();
  expect(gumSpy).not.toHaveBeenCalled();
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

  await act(async () => langBtn.click());
  expect(recs[1].abort).toHaveBeenCalledTimes(1);
  expect(recs[2].start).toHaveBeenCalledTimes(1);
  expect(recs[2].lang).toBe('en-US');
  expect(langBtn.textContent).toBe('EN');

  await act(async () => {
    recs[2].onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: 'hello' } }] });
  });
  expect(host.querySelector('textarea').value).toBe('草稿：你好世界hello');

  await act(async () => host.querySelector('button[aria-label="取消听写"]').click());
  expect(recs[2].abort).toHaveBeenCalledTimes(1);
  expect(host.querySelector('textarea').value).toBe('草稿：');
});

test('SettingsGeneralSection switches orbitLocale and updates real voice provider, vocabulary, and global Polish settings', async () => {
  const updateSpy = vi.spyOn(api, 'updateVoiceSettings').mockImplementation(async (patch) => {
    const cur = store.getState().voiceSettings ?? {
      provider: 'native',
      hubNativeAvailable: true,
      hasApiKey: false,
      polishEnabled: false,
    };
    return {
      ...cur,
      provider: patch.provider ?? cur.provider,
      endpointUrl: patch.endpointUrl ?? cur.endpointUrl,
      model: patch.model ?? cur.model,
      hasApiKey: patch.apiKey !== undefined ? Boolean(patch.apiKey) : cur.hasApiKey,
      customVocabulary: patch.customVocabulary ?? cur.customVocabulary,
      polishEnabled: patch.polishEnabled ?? cur.polishEnabled,
      polishEndpointUrl: patch.polishEndpointUrl ?? cur.polishEndpointUrl,
      polishModel: patch.polishModel ?? cur.polishModel,
    };
  });

  await act(async () => {
    root.render(
      createElement(SettingsGeneralSection, {
        workspaceName: 'Orbit',
        discoveryId: '',
        inDesktop: false,
        hasCurrentClient: false,
        voiceSettings: {
          provider: 'native',
          hubNativeAvailable: true,
          hasApiKey: false,
          polishEnabled: false,
        },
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

  // Switch engine to external and verify form expands.
  const engineGroup = host.querySelector('[role="group"][aria-label="听写引擎"]');
  const extBtn = [...engineGroup.querySelectorAll('button')].find((b) => b.textContent === '外置兼容服务');
  await act(async () => extBtn.click());
  expect(updateSpy).toHaveBeenCalledWith({ provider: 'external' });

  // Toggle global Polish switch and verify Polish endpoint/model card expands.
  const polishSwitch = host.querySelector('button[role="switch"][aria-labelledby="voice-polish-label"]');
  expect(polishSwitch).not.toBeNull();
  await act(async () => polishSwitch.click());
  expect(updateSpy).toHaveBeenCalledWith({ polishEnabled: true });
});

test('VoiceInputButton preserves unconsumed selection when switching locale before first transcript', async () => {
  const recs = [createFakeRecognition(), createFakeRecognition()];
  let idx = 0;
  await act(async () => {
    root.render(createElement(Harness, { initial: '甲旧乙', recognitionFactory: () => recs[idx++] }));
  });
  const ta = host.querySelector('textarea');
  ta.setSelectionRange(1, 2);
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
  const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
  await act(async () => {
    setter.call(ta, '初始语音手改');
    ta.dispatchEvent(new Event('input', { bubbles: true }));
  });
  expect(ta.value).toBe('初始语音手改');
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
  await act(async () => host.querySelector('button[aria-label="取消听写"]').click());
  expect(ta.value).toBe('初始语音手改');
});

test('mergeWebkitResultSegments preserves repeated trailing words and avoids duplicating merged middle segments', () => {
  const mkResults = (items) => items.map(([text, isFinal]) => ({ isFinal, length: 1, 0: { transcript: text } }));

  // Repeated word in tail ("再检查一次", "再") -> partial finalize ("再检查一次，") must NOT swallow "再".
  const caseA = mergeWebkitResultSegments(
    [
      { text: '再检查一次', isFinal: false },
      { text: '再', isFinal: false },
    ],
    mkResults([['再检查一次，', true]]),
  );
  expect(caseA.map((s) => s.text)).toEqual(['再检查一次，', '再']);

  // 3 segments where first two merge into 1 and 3rd is omitted -> must NOT duplicate 2nd segment and must keep 3rd.
  const caseB = mergeWebkitResultSegments(
    [
      { text: '甲', isFinal: false },
      { text: '乙', isFinal: false },
      { text: '丙', isFinal: false },
    ],
    mkResults([['甲乙', true]]),
  );
  expect(caseB.map((s) => s.text)).toEqual(['甲乙', '丙']);

  // 3 segments where first two merge and 3rd shifts to index 1 -> must NOT duplicate 3rd segment.
  const caseC = mergeWebkitResultSegments(
    [
      { text: '甲', isFinal: false },
      { text: '乙', isFinal: false },
      { text: '丙', isFinal: false },
    ],
    mkResults([
      ['甲乙', true],
      ['丙', false],
    ]),
  );
  expect(caseC.map((s) => s.text)).toEqual(['甲乙', '丙']);

  // English full merge with punctuation and casing change -> zero duplication.
  const caseD = mergeWebkitResultSegments(
    [
      { text: 'hello', isFinal: false },
      { text: 'world', isFinal: false },
    ],
    mkResults([['Hello, world!', true]]),
  );
  expect(caseD.map((s) => s.text)).toEqual(['Hello, world!']);

  // Mid-sentence comma inserted into segment 0 while segment 1 repeats segment 0's tail word -> must NOT swallow segment 1.
  const caseE = mergeWebkitResultSegments(
    [
      { text: '我想说谢谢', isFinal: false },
      { text: '谢谢', isFinal: false },
    ],
    mkResults([['我想说，谢谢。', true]]),
  );
  expect(caseE.map((s) => s.text)).toEqual(['我想说，谢谢。', '谢谢']);

  // Mid-sentence comma inserted into segment 0 while merging segment 1 into segment 0 -> must NOT duplicate segment 1.
  const caseF = mergeWebkitResultSegments(
    [
      { text: '今天先改代码', isFinal: false },
      { text: '明天发版', isFinal: false },
    ],
    mkResults([['今天，先改代码，明天发版。', true]]),
  );
  expect(caseF.map((s) => s.text)).toEqual(['今天，先改代码，明天发版。']);
});

test('starting dictation in session B while session A is polishing does not roll back session A draft', async () => {
  let resolvePolishA;
  const recA = createFakeRecognition();
  const recB = createFakeRecognition();

  store.setState({
    voiceSettings: {
      provider: 'native',
      hubNativeAvailable: false,
      hasApiKey: false,
      polishEnabled: true,
      polishEndpointUrl: 'http://127.0.0.1:11434/v1/chat/completions',
    },
  });
  voiceDictationController.setTestHooks({
    polishAudioText: () =>
      new Promise((resolve) => {
        resolvePolishA = resolve;
      }),
  });

  composerDrafts.set('task-a', { text: '原A：', refIds: [] });
  await act(async () => {
    root.render(
      createElement(Harness, {
        key: 'task-a:draft',
        initial: '原A：',
        scopeKey: 'task-a:draft',
        persistentDraftKey: 'task-a',
        recognitionFactory: () => recA,
      }),
    );
  });

  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => {
    recA.onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: '黑笔8' } }] });
  });
  // Sync draft to composerDrafts before switching to task B, mirroring SessionComposer.
  composerDrafts.set('task-a', { text: '原A：黑笔8', refIds: [] });

  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  await act(async () => {
    recA.onend();
  });
  expect(voiceDictationController.getSnapshot().phase).toBe('polishing');

  // Switch to session B while session A is polishing and try starting mic in B.
  await act(async () => {
    root.render(
      createElement(Harness, {
        key: 'task-b:draft',
        initial: '会话B',
        scopeKey: 'task-b:draft',
        persistentDraftKey: 'task-b',
        recognitionFactory: () => recB,
      }),
    );
  });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());

  // Session B must NOT preempt or roll back session A!
  expect(recB.start).not.toHaveBeenCalled();
  expect(composerDrafts.get('task-a').text).toBe('原A：黑笔8');

  // Resolve session A's polish -> session A receives the polished result intact.
  await act(async () => {
    resolvePolishA({ text: 'Hebi8' });
    await Promise.resolve();
  });
  expect(composerDrafts.get('task-a').text).toBe('原A：Hebi8');
  expect(voiceDictationController.getSnapshot().phase).toBe('idle');
});

test('manual edits made while WAV transcription is pending are preserved alongside the transcribed text', async () => {
  let resolveTranscribe;
  voiceDictationController.setTestHooks({
    hasRecorderSupport: () => true,
    audioRecorderFactory: async () => ({
      stop: async () => ({
        blob: new Blob([new Uint8Array([1, 2, 3])], { type: 'audio/wav' }),
        durationMs: 300,
        usedBareFallback: false,
        sampleCount: 4800,
      }),
      cancel: vi.fn(),
      isUsedBareFallback: () => false,
    }),
    transcribeAudio: () =>
      new Promise((resolve) => {
        resolveTranscribe = resolve;
      }),
    polishAudioText: async ({ text }) => ({ text: text.replace('黑笔8', 'Hebi8') }),
  });

  store.setState({
    voiceSettings: {
      provider: 'external',
      hubNativeAvailable: false,
      endpointUrl: 'http://127.0.0.1:8000',
      hasApiKey: false,
      polishEnabled: true,
    },
  });

  await act(async () => {
    root.render(createElement(Harness, { key: 'wav-edit', initial: '原文', scopeKey: 'wav-edit' }));
  });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  expect(voiceDictationController.getSnapshot().phase).toBe('transcribing');

  // User manually appends "补充" while waiting for /api/audio/transcribe.
  const ta = host.querySelector('textarea');
  const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
  await act(async () => {
    setter.call(ta, '原文补充');
    ta.dispatchEvent(new Event('input', { bubbles: true }));
  });
  expect(ta.value).toBe('原文补充');

  // Transcription resolves -> manual edit "原文补充" is preserved AND transcribed text is inserted + polished!
  await act(async () => {
    resolveTranscribe({ text: '黑笔8完成' });
    await Promise.resolve();
    await Promise.resolve();
  });
  expect(ta.value).toBe('原文补充Hebi8完成');
});
