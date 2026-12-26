// @vitest-environment happy-dom
import { act, createElement, useRef, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { Composer } from '../src/session/Composer';
import {
  VoiceInputButton,
  insertTranscriptAtSelection,
} from '../src/session/VoiceInputButton';
import {
  mergeWebkitResultSegments,
  voiceDictationController,
} from '../src/lib/voiceDictation';
import {
  VoiceVadEngine,
  canUseExternalTts,
  classifyVoiceUtterance,
  splitSpokenSentences,
  stripSpeakableMarkdown,
  voiceCallController,
} from '../src/lib/voiceCall';
import { buildSegments } from '../src/lib/segments';
import { Segments } from '../src/session/Segments';
import { VoiceCallBar, VoiceCallButton } from '../src/session/VoiceCallControls';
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
  voiceCallController.resetForTests();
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
  voiceCallController.resetForTests();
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

test('voiceCall pure helpers strip markdown/code, split sentences, classify VAD/PTT utterances, and detect TTS routing', () => {
  const md = '先看结论。\n```ts\nconst secret = 123;\n```\n第二句在这里！\n| a | b |\n| - | - |\n详情见 [文档](https://example.com)。';
  const cleaned = stripSpeakableMarkdown(md);
  expect(cleaned).not.toContain('const secret');
  expect(cleaned).not.toContain('https://example.com');
  expect(cleaned).toContain('先看结论');
  expect(cleaned).toContain('文档');
  expect(splitSpokenSentences(md)).toEqual(['先看结论。', '第二句在这里！', '详情见 文档。']);

  // Table-driven utterance classification (VAD misfire filter vs stop keywords vs PTT pass-through)
  const cases = [
    { raw: '嗯', mode: 'vad', want: 'ignore' },
    { raw: '好的', mode: 'vad', want: 'ignore' },
    { raw: 'ok hi', mode: 'vad', want: 'ignore' },
    { raw: '停', mode: 'vad', want: 'stop_tts' },
    { raw: '别说了！', mode: 'vad', want: 'stop_tts' },
    { raw: 'Stop.', mode: 'vad', want: 'stop_tts' },
    { raw: '止めて', mode: 'vad', want: 'stop_tts' },
    { raw: '帮我查一下日志', mode: 'vad', want: 'send' },
    { raw: 'check the build now', mode: 'vad', want: 'send' },
    { raw: '好的', mode: 'ptt', want: 'send' },
    { raw: 'stop', mode: 'ptt', want: 'stop_tts' },
  ];
  for (const tc of cases) {
    expect(classifyVoiceUtterance(tc.raw, tc.mode).action).toBe(tc.want);
  }

  expect(canUseExternalTts(null)).toBe(false);
  expect(canUseExternalTts({ provider: 'native', hubNativeAvailable: true, hasApiKey: false, polishEnabled: false, ttsEnabled: true })).toBe(false);
  expect(canUseExternalTts({ provider: 'native', hubNativeAvailable: true, hasApiKey: false, polishEnabled: false, ttsEnabled: true, ttsEndpointUrl: 'http://127.0.0.1:8766' })).toBe(true);
  expect(canUseExternalTts({ provider: 'external', hubNativeAvailable: false, endpointUrl: 'http://127.0.0.1:8000', hasApiKey: false, polishEnabled: false, ttsEnabled: true })).toBe(true);
  expect(canUseExternalTts({ provider: 'native', hubNativeAvailable: true, hasApiKey: false, polishEnabled: false, ttsEnabled: false, ttsEndpointUrl: 'http://127.0.0.1:8766' })).toBe(false);
});

test('VoiceVadEngine preserves 240ms pre-roll, commits after ~820ms silence, and triggers >=240ms barge-in', () => {
  const vad = new VoiceVadEngine();
  const makeTone = (amp, ms) => {
    const n = Math.round((16000 * ms) / 1000);
    const buf = new Float32Array(n);
    for (let i = 0; i < n; i++) buf[i] = amp * Math.sin((2 * Math.PI * 300 * i) / 16000);
    return buf;
  };
  const quiet = makeTone(0.0005, 80);
  const voice = makeTone(0.25, 80);

  // Prime pre-roll with quiet frames
  for (let i = 0; i < 4; i++) {
    expect(vad.pushFrame({ samples16k: quiet, isSpeaking: false, mode: 'vad', pttPressed: false }).utterance).toBeNull();
  }
  // 320ms speech onset
  for (let i = 0; i < 4; i++) {
    vad.pushFrame({ samples16k: voice, isSpeaking: false, mode: 'vad', pttPressed: false });
  }
  // Silence until commit (~820ms => 11 frames of 80ms)
  let committed = null;
  for (let i = 0; i < 12; i++) {
    const r = vad.pushFrame({ samples16k: quiet, isSpeaking: false, mode: 'vad', pttPressed: false });
    if (r.utterance) {
      committed = r.utterance;
      break;
    }
  }
  expect(committed).not.toBeNull();
  expect(committed.length).toBeGreaterThan(16000 * 0.5);

  // While speaking, >=240ms continuous voice triggers immediate barge-in
  let barged = false;
  for (let i = 0; i < 5; i++) {
    const r = vad.pushFrame({ samples16k: voice, isSpeaking: true, mode: 'vad', pttPressed: false });
    if (r.bargeIn) {
      barged = true;
      break;
    }
  }
  expect(barged).toBe(true);
});

test('Claude Duet bilingual Say bubble renders inline waveform play button, collapsed-by-default spoken toggle, and voice-origin injected bubble', async () => {
  voiceCallController.setTestHooks({ previewMode: true, previewSpeakMs: 5000 });
  const segs = buildSegments(
    [
      {
        seq: 10,
        eventId: 'evt_duet_1',
        streamId: 'task:t1',
        taskId: 't1',
        attemptId: 'att1',
        projectId: 'orbit',
        actorKind: 'agent',
        actorId: 'agent:hub-node',
        kind: 'acp.message_batch',
        visibility: 'raw_acp',
        createdAt: 1700000000000,
        payload: {
          source: 'bus_say',
          phase: 'final_answer',
          text: '已经核对完配置，可以直接启动服务。',
          spoken: '設定の確認が終わりました。このまま起動して大丈夫ですよ。',
        },
      },
    ],
    [
      {
        inputId: 'inp_voice_1',
        attemptId: 'att1',
        body: '帮我确认一下服务配置',
        seq: 5,
        createdAt: 1700000000000,
        voiceMode: true,
      },
    ],
  );

  await act(async () => {
    root.render(createElement(Segments, { segs, voiceMode: true }));
  });

  // Injected user bubble carries data-voice-origin="true" and inline waveform glyph.
  const injected = host.querySelector('.it.u.u-injected');
  expect(injected?.getAttribute('data-voice-origin')).toBe('true');
  expect(injected?.querySelector('.voice-origin-ico')).not.toBeNull();

  // Bilingual Say bubble renders play button + primary text + collapsed subtitle disclosure by default.
  expect(host.querySelector('.say-spoken-sub')).toBeNull();
  const toggleBtn = host.querySelector('button.say-spoken-toggle');
  expect(toggleBtn?.getAttribute('aria-expanded')).toBe('false');

  await act(async () => toggleBtn.click());
  expect(toggleBtn?.getAttribute('aria-expanded')).toBe('true');
  expect(host.querySelector('.say-spoken-sub')?.textContent).toBe('設定の確認が終わりました。このまま起動して大丈夫ですよ。');

  // Clicking inline play toggles .is-speaking and clicking again stops immediately.
  const playBtn = host.querySelector('button.say-voice-play');
  await act(async () => playBtn.click());
  expect(playBtn?.classList.contains('is-speaking')).toBe(true);
  await act(async () => playBtn.click());
  expect(playBtn?.classList.contains('is-speaking')).toBe(false);
});

test('VoiceCallController enforces active-session bus_say auto-speak, TTS fallback, <100ms barge-in, preview purity, and mic mutual exclusion', async () => {
  const synthCalls = [];
  const browserCalls = [];
  let abortedPlayback = false;
  let releasePlayback;

  voiceCallController.setTestHooks({
    previewMode: false,
    hasMicSupport: () => true,
    getUserMedia: async () => ({ getTracks: () => [{ stop: vi.fn() }] }),
    createAudioContext: () => ({
      sampleRate: 16000,
      state: 'running',
      createMediaStreamSource: () => ({ connect: vi.fn(), disconnect: vi.fn() }),
      createGain: () => ({ gain: { value: 0 }, connect: vi.fn(), disconnect: vi.fn() }),
      createScriptProcessor: () => ({ connect: vi.fn(), disconnect: vi.fn(), onaudioprocess: null }),
      close: vi.fn(),
    }),
    synthesizeSpeech: async (req) => {
      synthCalls.push(req.input);
      return new Blob([new Uint8Array([1, 2, 3, 4])], { type: 'audio/wav' });
    },
    playAudioBlob: (_blob, signal) =>
      new Promise((resolve) => {
        signal.addEventListener('abort', () => {
          abortedPlayback = true;
          resolve();
        });
        releasePlayback = resolve;
      }),
    speakBrowser: async (text, lang) => {
      browserCalls.push({ text, lang });
    },
  });

  store.setState({
    voiceSettings: {
      provider: 'native',
      hubNativeAvailable: true,
      hasApiKey: false,
      polishEnabled: false,
      ttsEnabled: true,
      ttsEndpointUrl: 'http://127.0.0.1:8766',
      ttsModel: 'Irodori-TTS-v4.1-Small-MF-fp16',
      ttsVoice: 'assistant-ja',
      ttsSpokenLang: 'ja-JP',
    },
  });

  const submitted = [];
  const CallHarness = () =>
    createElement(
      'div',
      null,
      createElement(VoiceCallBar, { scopeKey: 'call:t1' }),
      createElement(VoiceCallButton, {
        scopeKey: 'call:t1',
        taskId: 't1',
        getInitialReplies: () => [{ eventId: 'old_1', seq: 1, text: '历史消息不重播' }],
        onSubmitUtterance: (t) => {
          submitted.push(t);
        },
      }),
    );

  await act(async () => {
    root.render(createElement(CallHarness));
  });

  const callBtn = host.querySelector('button.voice-call-btn');
  await act(async () => callBtn.click());
  expect(host.querySelector('.voice-call-bar')).not.toBeNull();
  expect(voiceCallController.getSnapshot().active).toBe(true);

  // Historical reply & background task reply MUST NOT be spoken.
  await act(async () => {
    voiceCallController.observeBusReplies('t1', [{ eventId: 'old_1', seq: 1, text: '历史消息不重播' }]);
    voiceCallController.observeBusReplies('other_task', [{ eventId: 'bg_1', seq: 20, text: '后台会话消息' }]);
    await Promise.resolve();
  });
  expect(synthCalls).toEqual([]);

  // New bus_say(to="user") in active task auto-speaks spoken script via /api/audio/speech!
  await act(async () => {
    voiceCallController.observeBusReplies('t1', [
      { eventId: 'new_1', seq: 2, text: '中文正文', spoken: '最初の文です。次の文です。' },
    ]);
    await Promise.resolve();
    await Promise.resolve();
  });
  expect(synthCalls).toEqual(['最初の文です。', '次の文です。']);
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('new_1');

  // Barge-in during playback via sustained >=240ms user voice (300 Hz AC tone passing 80 Hz HPF) aborts immediately.
  const loud = new Float32Array(1280);
  for (let i = 0; i < loud.length; i++) {
    loud[i] = 0.35 * Math.sin((2 * Math.PI * 300 * i) / 16000);
  }
  await act(async () => {
    for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(loud);
    await Promise.resolve();
  });
  expect(abortedPlayback).toBe(true);
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();
  releasePlayback?.();

  // Unconfigured TTS falls back cleanly to browser speechSynthesis.
  store.setState({
    voiceSettings: {
      provider: 'native',
      hubNativeAvailable: true,
      hasApiKey: false,
      polishEnabled: false,
      ttsEnabled: false,
    },
  });
  await act(async () => {
    voiceCallController.observeBusReplies('t1', [
      { eventId: 'new_2', seq: 3, text: '浏览器兜底朗读测试。' },
    ]);
    await Promise.resolve();
    await Promise.resolve();
  });
  expect(browserCalls).toEqual([{ text: '浏览器兜底朗读测试。', lang: 'zh-CN' }]);

  // Starting manual dictation cleanly stops active Voice Call (mic mutual exclusion).
  const rec = createFakeRecognition();
  const unreg = voiceDictationController.registerTarget({
    scopeKey: 'dict:t1',
    getValue: () => '',
    setValue: () => {},
    getSelection: () => ({ start: 0, end: 0 }),
    focusCursor: () => {},
    recognitionFactory: () => rec,
  });
  await act(async () => {
    await voiceDictationController.start('dict:t1');
  });
  expect(voiceCallController.getSnapshot().active).toBe(false);
  expect(voiceDictationController.getSnapshot().phase).toBe('listening');
  unreg();
});

test('SettingsGeneralSection saves TTS endpoint, model, voice, and spoken language', async () => {
  const updateSpy = vi.spyOn(api, 'updateVoiceSettings').mockImplementation(async (patch) => ({
    provider: 'native',
    hubNativeAvailable: true,
    hasApiKey: false,
    polishEnabled: false,
    ttsEnabled: patch.ttsEnabled ?? true,
    ttsEndpointUrl: patch.ttsEndpointUrl ?? 'http://127.0.0.1:8766',
    ttsModel: patch.ttsModel ?? 'Irodori-TTS-v4.1-Small-MF-fp16',
    ttsVoice: patch.ttsVoice ?? 'assistant-ja',
    ttsSpokenLang: patch.ttsSpokenLang ?? 'ja-JP',
  }));

  await act(async () => {
    root.render(
      createElement(SettingsGeneralSection, {
        workspaceName: 'Test Hub',
        discoveryId: 'disc-1',
        inDesktop: false,
        hasCurrentClient: false,
        voiceSettings: {
          provider: 'native',
          hubNativeAvailable: true,
          hasApiKey: false,
          polishEnabled: false,
          ttsEnabled: true,
          ttsEndpointUrl: '',
          ttsModel: '',
          ttsVoice: '',
          ttsSpokenLang: '',
        },
        onRefreshAll: vi.fn(),
        onCopyValue: vi.fn(),
      }),
    );
  });

  // Switch spoken language to Japanese
  const langGroup = host.querySelector('[role="group"][aria-label="口语播报语言"]');
  const jaBtn = Array.from(langGroup.querySelectorAll('button')).find((b) => b.textContent === '日本語');
  await act(async () => jaBtn.click());
  expect(updateSpy).toHaveBeenCalledWith({ ttsSpokenLang: 'ja-JP' });

  // Fill TTS card inputs and save
  const ttsCard = host.querySelector('[aria-label="语音播报与纯语音模式配置"]');
  const inputs = ttsCard.querySelectorAll('input');
  const setInput = (el, val) => {
    const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
    setter.call(el, val);
    el.dispatchEvent(new Event('input', { bubbles: true }));
  };
  await act(async () => {
    setInput(inputs[0], 'http://127.0.0.1:8766');
    setInput(inputs[1], 'Irodori-TTS-v4.1-Small-MF-fp16');
    setInput(inputs[2], 'assistant-ja');
  });
  const saveBtn = Array.from(ttsCard.querySelectorAll('button')).find((b) => b.textContent.includes('保存语音播报配置'));
  await act(async () => saveBtn.click());
  expect(updateSpy).toHaveBeenCalledWith({
    ttsEnabled: true,
    ttsEndpointUrl: 'http://127.0.0.1:8766',
    ttsModel: 'Irodori-TTS-v4.1-Small-MF-fp16',
    ttsVoice: 'assistant-ja',
  });
});

test('VoiceCallController guards stale polish failures, mic async races, and ready-only handoff with baselineSeq preservation', async () => {
  const makeTone = (amp, ms) => {
    const n = Math.round((16000 * ms) / 1000);
    const buf = new Float32Array(n);
    for (let i = 0; i < n; i++) buf[i] = amp * Math.sin((2 * Math.PI * 300 * i) / 16000);
    return buf;
  };
  const quiet = makeTone(0.0005, 80);
  const voice = makeTone(0.25, 80);

  // 1. Stale polish failure after hangup MUST NOT submit utterance or enter phase='thinking'.
  let rejectPolish;
  const submitted = [];
  store.setState({
    voiceSettings: {
      provider: 'external',
      endpointUrl: 'http://127.0.0.1:8765',
      hubNativeAvailable: true,
      hasApiKey: false,
      polishEnabled: true,
      polishEndpointUrl: 'http://127.0.0.1:8765',
      ttsEnabled: false,
    },
  });
  voiceCallController.setTestHooks({
    previewMode: false,
    hasMicSupport: () => true,
    getUserMedia: async () => ({ getTracks: () => [{ stop: vi.fn() }] }),
    createAudioContext: () => ({
      sampleRate: 16000,
      state: 'running',
      createMediaStreamSource: () => ({ connect: vi.fn(), disconnect: vi.fn() }),
      createGain: () => ({ gain: { value: 0 }, connect: vi.fn(), disconnect: vi.fn() }),
      createScriptProcessor: () => ({ connect: vi.fn(), disconnect: vi.fn(), onaudioprocess: null }),
      close: vi.fn(),
    }),
    transcribeAudio: async () => ({ text: '请帮我检查最新提交记录' }),
    polishAudioText: () =>
      new Promise((_res, rej) => {
        rejectPolish = rej;
      }),
  });

  const unreg1 = voiceCallController.registerTarget({
    scopeKey: 'call:stale-polish',
    taskId: 't_old',
    isBusy: () => true,
    onSubmitUtterance: (text) => {
      submitted.push(text);
    },
  });
  await voiceCallController.start('call:stale-polish');
  for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(voice);
  for (let i = 0; i < 12; i++) voiceCallController.feedTestPcmFrame(quiet);
  await Promise.resolve();
  await Promise.resolve();
  expect(typeof rejectPolish).toBe('function');

  // Hang up while polish is still in-flight, then fail the stale polish request.
  voiceCallController.stop();
  rejectPolish(new Error('network reset'));
  await Promise.resolve();
  await Promise.resolve();
  await Promise.resolve();
  expect(submitted).toEqual([]);
  expect(voiceCallController.getSnapshot().active).toBe(false);
  expect(voiceCallController.getSnapshot().phase).toBe('idle');
  unreg1();

  // 2a. Unmounting target while start() awaits manual dictation finish() MUST NOT open mic or activate.
  let resolveDictFinish;
  const finishSpy = vi.spyOn(voiceDictationController, 'finish').mockImplementation(
    () =>
      new Promise((resolve) => {
        resolveDictFinish = () => {
          vi.spyOn(voiceDictationController, 'getSnapshot').mockReturnValue({
            phase: 'idle',
            engine: null,
            scopeKey: null,
            locale: 'zh-CN',
            level: 0,
            partialText: '',
            notice: '',
          });
          resolve();
        };
      }),
  );
  const dictSnapSpy = vi.spyOn(voiceDictationController, 'getSnapshot').mockReturnValue({
    phase: 'listening',
    engine: 'webkit',
    scopeKey: 'dict:t2',
    locale: 'zh-CN',
    level: 0.2,
    partialText: '',
    notice: '',
  });
  const gumSpy = vi.fn(async () => ({ getTracks: () => [{ stop: vi.fn() }] }));
  voiceCallController.setTestHooks({ previewMode: false, hasMicSupport: () => true, getUserMedia: gumSpy });

  const unregUnmount = voiceCallController.registerTarget({
    scopeKey: 'call:unmount-race',
    taskId: 't2',
    isBusy: () => false,
    onSubmitUtterance: () => {},
  });
  const startPromise = voiceCallController.start('call:unmount-race');
  unregUnmount(); // Target unmounts while awaiting dictation finish
  resolveDictFinish();
  await startPromise;
  expect(gumSpy).not.toHaveBeenCalled();
  expect(voiceCallController.getSnapshot().active).toBe(false);
  finishSpy.mockRestore();
  dictSnapSpy.mockRestore();

  // 2b. Late ctx.resume() from Session 1 MUST NOT stop/close Session 2's active mic resources.
  let resolveResume1;
  const stop1 = vi.fn();
  const stop2 = vi.fn();
  const close1 = vi.fn();
  const close2 = vi.fn();
  let sessionCount = 0;
  voiceCallController.setTestHooks({
    previewMode: false,
    hasMicSupport: () => true,
    getUserMedia: async () => {
      sessionCount += 1;
      const trackStop = sessionCount === 1 ? stop1 : stop2;
      return { getTracks: () => [{ stop: trackStop }] };
    },
    createAudioContext: () => {
      if (sessionCount === 1) {
        return {
          sampleRate: 16000,
          state: 'suspended',
          resume: () => new Promise((r) => { resolveResume1 = r; }),
          createMediaStreamSource: () => ({ connect: vi.fn(), disconnect: vi.fn() }),
          createGain: () => ({ gain: { value: 0 }, connect: vi.fn(), disconnect: vi.fn() }),
          createScriptProcessor: () => ({ connect: vi.fn(), disconnect: vi.fn(), onaudioprocess: null }),
          close: close1,
        };
      }
      return {
        sampleRate: 16000,
        state: 'running',
        createMediaStreamSource: () => ({ connect: vi.fn(), disconnect: vi.fn() }),
        createGain: () => ({ gain: { value: 0 }, connect: vi.fn(), disconnect: vi.fn() }),
        createScriptProcessor: () => ({ connect: vi.fn(), disconnect: vi.fn(), onaudioprocess: null }),
        close: close2,
      };
    },
  });
  const unregA = voiceCallController.registerTarget({ scopeKey: 'call:s1', taskId: 's1', isBusy: () => false, onSubmitUtterance: () => {} });
  const unregB = voiceCallController.registerTarget({ scopeKey: 'call:s2', taskId: 's2', isBusy: () => false, onSubmitUtterance: () => {} });
  const p1 = voiceCallController.start('call:s1');
  await Promise.resolve();
  await Promise.resolve();
  voiceCallController.stop();
  await voiceCallController.start('call:s2');
  expect(voiceCallController.getSnapshot().active).toBe(true);
  expect(voiceCallController.getSnapshot().scopeKey).toBe('call:s2');

  // Late resume from s1 resolves now — s2's track and AudioContext MUST remain open.
  resolveResume1?.();
  await p1;
  expect(stop2).not.toHaveBeenCalled();
  expect(close2).not.toHaveBeenCalled();
  expect(voiceCallController.getSnapshot().active).toBe(true);
  voiceCallController.stop();
  expect(stop2).toHaveBeenCalledTimes(1);
  expect(close2).toHaveBeenCalledTimes(1);
  unregA();
  unregB();

  // 3. Handoff skips disabled loading composer and preserves pre-send baselineSeq for existing tasks (no history replay).
  const spokenTexts = [];
  voiceCallController.setTestHooks({
    previewMode: false,
    hasMicSupport: () => true,
    getUserMedia: async () => ({ getTracks: () => [{ stop: vi.fn() }] }),
    createAudioContext: () => ({
      sampleRate: 16000,
      state: 'running',
      createMediaStreamSource: () => ({ connect: vi.fn(), disconnect: vi.fn() }),
      createGain: () => ({ gain: { value: 0 }, connect: vi.fn(), disconnect: vi.fn() }),
      createScriptProcessor: () => ({ connect: vi.fn(), disconnect: vi.fn(), onaudioprocess: null }),
      close: vi.fn(),
    }),
    speakBrowser: async (text) => {
      spokenTexts.push(text);
    },
  });
  store.setState({
    voiceSettings: {
      provider: 'native',
      hubNativeAvailable: true,
      hasApiKey: false,
      polishEnabled: false,
      ttsEnabled: false,
    },
  });

  const unregNew = voiceCallController.registerTarget({
    scopeKey: 'call:new-thread',
    taskId: null,
    isBusy: () => false,
    onSubmitUtterance: () => ({ taskId: 'hebi8', baselineSeq: 200 }),
  });
  await voiceCallController.start('call:new-thread');
  voiceCallController.prepareHandoff('hebi8', 200);
  unregNew(); // NewThreadPage unmounts during navigation

  // Disabled loading-state Composer mounts and unmounts — MUST NOT hijack handoff or hang up.
  const unregLoading = voiceCallController.registerTarget({
    scopeKey: 'call:hebi8:loading',
    taskId: 'hebi8',
    disabled: true,
    isBusy: () => false,
    onSubmitUtterance: () => {},
  });
  expect(voiceCallController.getSnapshot().active).toBe(true);
  expect(voiceCallController.getSnapshot().scopeKey).toBe('call:new-thread');
  unregLoading();
  expect(voiceCallController.getSnapshot().active).toBe(true);

  // Ready destination SessionConversation Composer mounts and accepts handoff with baselineSeq=200 intact.
  const unregReady = voiceCallController.registerTarget({
    scopeKey: 'call:hebi8:draft',
    taskId: 'hebi8',
    disabled: false,
    isBusy: () => false,
    onSubmitUtterance: () => {},
  });
  expect(voiceCallController.getSnapshot().active).toBe(true);
  expect(voiceCallController.getSnapshot().scopeKey).toBe('call:hebi8:draft');
  expect(voiceCallController.getSnapshot().taskId).toBe('hebi8');

  // Historical Hebi8 Say bubbles (seq <= 200) MUST NOT replay; only new reply (seq > 200) is spoken.
  voiceCallController.observeBusReplies('hebi8', [
    { eventId: 'h1', seq: 10, text: '历史播报一' },
    { eventId: 'h2', seq: 20, text: '历史播报二' },
    { eventId: 'h3', seq: 30, text: '历史播报三' },
    { eventId: 'h_new', seq: 205, text: '新回复正常播报。' },
  ]);
  await Promise.resolve();
  await Promise.resolve();
  expect(spokenTexts).toEqual(['新回复正常播报。']);
  unregReady();
});

test('prepareHandoff and isCallGenActive reject stale call generations across hangup and restart', async () => {
  voiceCallController.setTestHooks({ previewMode: true });
  let capturedGen = -1;
  const unreg = voiceCallController.registerTarget({
    scopeKey: 'call:new-thread',
    taskId: null,
    isBusy: () => false,
    onSubmitUtterance: (_text, callGen) => {
      capturedGen = callGen;
    },
  });

  await voiceCallController.start('call:new-thread');
  const gen1 = voiceCallController.getCallGen();
  expect(voiceCallController.isCallGenActive(gen1)).toBe(true);

  // Hang up call 1 and start call 2 on the same page.
  voiceCallController.stop();
  expect(voiceCallController.isCallGenActive(gen1)).toBe(false);

  await voiceCallController.start('call:new-thread');
  const gen2 = voiceCallController.getCallGen();
  expect(gen2).toBeGreaterThan(gen1);
  expect(voiceCallController.isCallGenActive(gen1)).toBe(false);
  expect(voiceCallController.isCallGenActive(gen2)).toBe(true);

  // A late callback from call 1 MUST NOT hijack call 2 via prepareHandoff.
  voiceCallController.prepareHandoff('old-chat', 0, gen1);
  expect(voiceCallController.getSnapshot().taskId).toBe(null);

  // Active call 2 handoff succeeds cleanly.
  voiceCallController.prepareHandoff('fresh-chat', 12, gen2);
  expect(voiceCallController.getSnapshot().taskId).toBe('fresh-chat');
  expect(capturedGen).toBe(-1);
  unreg();
});

test('Composer blocks voice auto-submit when needsVerifyAttemptId requires human site verification', async () => {
  const followupSpy = vi.spyOn(api, 'followup').mockResolvedValue({
    mode: 'queue',
    task: { taskId: 'verify-1' },
    dispatched: true,
  });

  voiceCallController.setTestHooks({
    previewMode: true,
    transcribeAudio: async () => ({ text: '继续帮我跑一下测试' }),
  });

  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const task = {
    taskId: 'verify-1',
    projectId: 'orbit',
    title: 'Interrupted task',
    goal: 'Check verify gate',
    requiredCapability: 'code',
    preferredAdapter: 'agy',
    state: 'needs_verification',
    openAnnotationCount: 0,
    deliveryCount: 0,
    queuedInputCount: 0,
    workerCount: 0,
    version: 1,
    readyVersion: 1,
    createdAt: Date.now(),
    updatedAt: Date.now(),
  };

  await act(async () => {
    root.render(
      createElement(
        QueryClientProvider,
        { client: qc },
        createElement(Composer, {
          task,
          members: [],
          editing: null,
          needsVerifyAttemptId: 'att-interrupted-1',
          onEditDone: () => {},
          machines: [],
          projects: [],
        }),
      ),
    );
  });

  const callBtn = host.querySelector('button.voice-call-btn');
  await act(async () => callBtn.click());
  expect(voiceCallController.getSnapshot().active).toBe(true);

  const makeTone = (amp, ms) => {
    const n = Math.round((16000 * ms) / 1000);
    const buf = new Float32Array(n);
    for (let i = 0; i < n; i++) buf[i] = amp * Math.sin((2 * Math.PI * 300 * i) / 16000);
    return buf;
  };
  const quiet = makeTone(0.0005, 80);
  const voice = makeTone(0.25, 80);
  await act(async () => {
    for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(voice);
    for (let i = 0; i < 12; i++) voiceCallController.feedTestPcmFrame(quiet);
    await Promise.resolve();
    await Promise.resolve();
  });

  expect(followupSpy).not.toHaveBeenCalled();
  followupSpy.mockRestore();
});
