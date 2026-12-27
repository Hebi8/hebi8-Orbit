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
  computeInterruptedSayPrefix,
  splitSpokenSentences,
  stripSpeakableMarkdown,
  voiceCallController,
} from '../src/lib/voiceCall';
import { buildSegments } from '../src/lib/segments';
import { Segments } from '../src/session/Segments';
import {
  VoiceCallBar,
  VoiceCallButton,
  extractBusReplyCandidates,
} from '../src/session/VoiceCallControls';
import { composerDrafts } from '../src/lib/drafts';
import { api } from '../src/lib/api';
import { createPreviewApi } from '../src/preview/api';
import { NewThreadPage } from '../src/pages/NewThreadPage';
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
  composerDrafts.clear('new-thread');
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
    transcribeAudio: async () => ({ text: '' }),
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
  const quiet = new Float32Array(1280);
  for (let i = 0; i < loud.length; i++) {
    loud[i] = 0.35 * Math.sin((2 * Math.PI * 300 * i) / 16000);
    quiet[i] = 0.0005 * Math.sin((2 * Math.PI * 300 * i) / 16000);
  }
  await act(async () => {
    for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(loud);
    await Promise.resolve();
  });
  expect(abortedPlayback).toBe(true);
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();
  releasePlayback?.();
  // Finish the barge-in speech with silence so VAD exits capture before testing browser fallback.
  await act(async () => {
    for (let i = 0; i < 12; i++) voiceCallController.feedTestPcmFrame(quiet);
    await new Promise((r) => setTimeout(r, 15));
  });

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

test('full-duplex v2 pure helpers: clause-first splitSpokenSentences, computeInterruptedSayPrefix, and editOf candidate folding', () => {
  // 1. Asymmetric clause-first splitting: Chunk 0 <= 36 chars at >=10-char clause break, rest <= 64 chars.
  const longSpeech =
    '我已经帮你核对完音频流和队列的源码，接下来准备先补齐协议层字段和存储层接口，然后继续改造前端打断截断逻辑以及全量回归测试，顺便确认一下本地构建和端到端预览都彻底无回归。';
  const chunks = splitSpokenSentences(longSpeech);
  expect(chunks.length).toBeGreaterThanOrEqual(3);
  expect(chunks[0]).toBe('我已经帮你核对完音频流和队列的源码，');
  expect(chunks[0].length).toBeLessThanOrEqual(36);
  for (let i = 1; i < chunks.length; i++) {
    expect(chunks[i].length).toBeLessThanOrEqual(64);
  }

  // Punctuationless long run still enforces Chunk 0 <= 36 and rest <= 64.
  const noPunct = '这是一段完全没有标点符号的连续中文口语播报内容需要保证首句不超过三十六个字并且后续分段都不超过六十四个字避免本地语音合成编译卡顿造成额外延迟';
  const hardChunks = splitSpokenSentences(noPunct);
  expect(hardChunks[0].length).toBeLessThanOrEqual(36);
  for (let i = 1; i < hardChunks.length; i++) {
    expect(hardChunks[i].length).toBeLessThanOrEqual(64);
  }

  // Explicit maxChunkLen preserves backward-compatible sentence grouping.
  expect(splitSpokenSentences(longSpeech, 220)).toEqual([longSpeech]);

  // 2. computeInterruptedSayPrefix: monolingual, bilingual (sentence-aligned & proportional), and near-end non-truncation.
  const monoSentences = ['第一句已经播完。', '第二句正在讲细节。', '第三句还没开始。'];
  const monoMid = computeInterruptedSayPrefix(monoSentences.join(''), undefined, monoSentences, 1, 0.5);
  expect(monoMid.wasTruncated).toBe(true);
  expect(monoMid.heardBody).toBe('第一句已经播完。第二句正在…');
  expect(monoMid.heardSpoken).toBeUndefined();

  const monoNearEnd = computeInterruptedSayPrefix(monoSentences.join(''), undefined, monoSentences, 2, 0.97);
  expect(monoNearEnd.wasTruncated).toBe(false);
  expect(monoNearEnd.heardBody).not.toMatch(/…$/);

  const biBody = '已经核对完配置。接下来直接启动服务。';
  const biSpoken = '設定の確認が終わりました。このまま起動して大丈夫ですよ。';
  const biSentences = splitSpokenSentences(biSpoken);
  const biMid = computeInterruptedSayPrefix(biBody, biSpoken, biSentences, 0, 0.5);
  expect(biMid.wasTruncated).toBe(true);
  expect(biMid.heardBody.endsWith('…')).toBe(true);
  expect(biMid.heardBody.length).toBeLessThan(biBody.length);
  expect(biMid.heardSpoken?.endsWith('…')).toBe(true);
  expect(biMid.heardSpoken).toContain('設定の確認');

  // 3. extractBusReplyCandidates folds editOf revisions in-place onto root origEventId.
  const candidates = extractBusReplyCandidates([
    {
      seq: 10,
      eventId: 'evt_say_root',
      streamId: 'task:t1',
      taskId: 't1',
      attemptId: 'att1',
      actorKind: 'agent',
      actorId: 'agent:hub',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      createdAt: 1700000000000,
      payload: { source: 'bus_say', phase: 'final_answer', text: '完整原始播报内容。', spoken: '元の発話です。' },
    },
    {
      seq: 12,
      eventId: 'evt_say_rev_int',
      streamId: 'task:t1',
      taskId: 't1',
      attemptId: 'att1',
      actorKind: 'human',
      actorId: 'voice_interrupt',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      createdAt: 1700000002000,
      payload: {
        source: 'bus_say',
        phase: 'final_answer',
        editOf: 'evt_say_root',
        interrupted: true,
        text: '完整原始…',
        spoken: '元の発…',
      },
    },
  ]);
  expect(candidates).toHaveLength(1);
  expect(candidates[0]).toMatchObject({
    eventId: 'evt_say_root',
    seq: 10,
    text: '完整原始…',
    spoken: '元の発…',
    phase: 'final_answer',
    edited: true,
    interrupted: true,
  });
});

test('Segments renders interrupted bus_say editOf revisions with data-interrupted and 已打断 label', async () => {
  const segs = buildSegments([
    {
      seq: 10,
      eventId: 'evt_root_1',
      streamId: 'task:t1',
      taskId: 't1',
      attemptId: 'att1',
      projectId: 'orbit',
      actorKind: 'agent',
      actorId: 'agent:hub',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      createdAt: 1700000000000,
      payload: { source: 'bus_say', phase: 'final_answer', text: '完整播报内容很长很长。' },
    },
    {
      seq: 11,
      eventId: 'evt_int_1',
      streamId: 'task:t1',
      taskId: 't1',
      attemptId: 'att1',
      projectId: 'orbit',
      actorKind: 'human',
      actorId: 'voice_interrupt',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      createdAt: 1700000005000,
      payload: { source: 'bus_say', phase: 'final_answer', editOf: 'evt_root_1', interrupted: true, text: '完整播报…' },
    },
  ]);

  await act(async () => {
    root.render(createElement(Segments, { segs, voiceMode: true }));
  });

  const rows = host.querySelectorAll('.bus-reply-seg');
  expect(rows).toHaveLength(1);
  expect(rows[0].getAttribute('data-event-id')).toBe('evt_root_1');
  expect(rows[0].getAttribute('data-interrupted')).toBe('true');
  expect(rows[0].textContent).toContain('完整播报…');
  expect(rows[0].querySelector('.say-msg-edited')?.textContent).toBe(' · 已打断');
});

test('VoiceCallController full-duplex v2: barge-in send/stop_tts/ignore, earcons, progress preemption, and Composer inject-first', async () => {
  const makeTone = (amp, ms) => {
    const n = Math.round((16000 * ms) / 1000);
    const buf = new Float32Array(n);
    for (let i = 0; i < n; i++) buf[i] = amp * Math.sin((2 * Math.PI * 300 * i) / 16000);
    return buf;
  };
  const quiet = makeTone(0.0005, 80);
  const voice = makeTone(0.35, 80);

  const earcons = [];
  const interruptCalls = [];
  const synthInputs = [];
  let transcriptQueue = [];
  let releaseChunk;
  const playReleases = [];

  const setupHooks = () => {
    voiceCallController.setTestHooks({
      previewMode: false,
      thinkingPulseInitialMs: 30,
      thinkingPulseRepeatMs: 40,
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
      playEarcon: (kind) => earcons.push(kind),
      getPlaybackProgress: () => 0.45,
      transcribeAudio: async () => ({ text: transcriptQueue.shift() ?? '' }),
      synthesizeSpeech: async (req) => {
        synthInputs.push(req.input);
        return new Blob([new Uint8Array([1, 2, 3, 4])], { type: 'audio/wav' });
      },
      playAudioBlob: (_blob, signal) =>
        new Promise((resolve) => {
          const done = () => resolve();
          signal.addEventListener('abort', done, { once: true });
          releaseChunk = done;
          playReleases.push(done);
        }),
      interruptVoiceSay: async (taskId, req) => {
        interruptCalls.push({ taskId, req });
        return { ok: true, eventId: req.eventId, revisionEventId: 'evt_rev_1', seq: 99 };
      },
    });
  };

  store.setState({
    voiceSettings: {
      provider: 'native',
      hubNativeAvailable: true,
      hasApiKey: false,
      polishEnabled: false,
      ttsEnabled: true,
      ttsEndpointUrl: 'http://127.0.0.1:8766',
    },
  });

  // 1. Progress preemption: newer bus_say skips remaining sentences of active non-final progress Say
  //    and drops queued non-final progress bubbles.
  setupHooks();
  let baselineSeq = 10;
  const submitted = [];
  const unreg = voiceCallController.registerTarget({
    scopeKey: 'call:fd-1',
    taskId: 't_fd',
    isBusy: () => true,
    getBaselineSeq: () => baselineSeq,
    onSubmitUtterance: (text, _gen, viNote) => {
      submitted.push({ text, viNote });
    },
  });
  await voiceCallController.start('call:fd-1', [], baselineSeq);

  voiceCallController.observeBusReplies('t_fd', [
    {
      eventId: 'prog_1',
      seq: 11,
      phase: 'commentary',
      text: '第一句进展正在播报。第二句进展应该被跳过。第三句进展也跳过。',
    },
  ]);
  await Promise.resolve();
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('prog_1');

  // Arrive a newer final bubble while prog_1 chunk 0 is still playing -> skips prog_1 chunks 1..2!
  voiceCallController.observeBusReplies('t_fd', [
    { eventId: 'prog_1', seq: 11, phase: 'commentary', text: '第一句进展正在播报。第二句进展应该被跳过。第三句进展也跳过。' },
    { eventId: 'prog_stale', seq: 12, phase: 'commentary', text: '排队中的旧进展。' },
    { eventId: 'final_1', seq: 13, phase: 'final_answer', text: '最新结论直接播报。接下来继续说明细节。' },
  ]);
  baselineSeq = 13;

  // Finish prog_1 chunk 0 -> immediately advances to final_1 (skipping prog_1 chunk 1/2 AND prog_stale)!
  releaseChunk?.();
  await new Promise((r) => setTimeout(r, 15));
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('final_1');
  expect(synthInputs).not.toContain('第三句进展也跳过。');
  expect(synthInputs).not.toContain('排队中的旧进展。');

  // 2. Barge-in + VAD 'ignore' (2-char cough): stops audio immediately WITHOUT calling interruptVoiceSay or onSubmitUtterance!
  transcriptQueue = ['嗯'];
  for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(voice);
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();
  for (let i = 0; i < 12; i++) voiceCallController.feedTestPcmFrame(quiet);
  await new Promise((r) => setTimeout(r, 15));
  expect(interruptCalls).toHaveLength(0);
  expect(submitted).toHaveLength(0);
  expect(earcons).toEqual([]);

  // 3. Barge-in + 'stop_tts' ("别说了"): calls interruptVoiceSay directly without dispatching a turn.
  voiceCallController.observeBusReplies('t_fd', [
    { eventId: 'say_stop_me', seq: 15, phase: 'final_answer', text: '这里是一段比较长的回复用来测试喊停打断截断功能。' },
  ]);
  baselineSeq = 15;
  await Promise.resolve();
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('say_stop_me');

  transcriptQueue = ['别说了'];
  for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(voice);
  for (let i = 0; i < 12; i++) voiceCallController.feedTestPcmFrame(quiet);
  await new Promise((r) => setTimeout(r, 15));
  expect(interruptCalls).toHaveLength(1);
  expect(interruptCalls[0].taskId).toBe('t_fd');
  expect(interruptCalls[0].req.eventId).toBe('say_stop_me');
  expect(interruptCalls[0].req.heardBody.endsWith('…')).toBe(true);
  expect(submitted).toHaveLength(0);
  expect(earcons).toContain('commit');

  // Re-observing the edited/interrupted candidate MUST NOT re-speak it!
  const synthBeforeFold = synthInputs.length;
  voiceCallController.observeBusReplies('t_fd', [
    { eventId: 'say_stop_me', seq: 15, phase: 'final_answer', edited: true, interrupted: true, text: interruptCalls[0].req.heardBody },
  ]);
  await Promise.resolve();
  expect(synthInputs.length).toBe(synthBeforeFold);

  // 4. Barge-in + 'send': passes voiceInterrupt into onSubmitUtterance, plays commit + thinking_pulse earcons,
  //    and cancels thinking_pulse when the next bus_say starts speaking.
  voiceCallController.observeBusReplies('t_fd', [
    { eventId: 'say_barge_send', seq: 20, phase: 'final_answer', text: '我先说明第一点原因，再说明第二点原因。' },
  ]);
  baselineSeq = 20;
  await Promise.resolve();
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('say_barge_send');

  earcons.length = 0;
  transcriptQueue = ['直接给我改代码吧'];
  for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(voice);
  for (let i = 0; i < 12; i++) voiceCallController.feedTestPcmFrame(quiet);
  await new Promise((r) => setTimeout(r, 50));

  expect(submitted).toHaveLength(1);
  expect(submitted[0].text).toBe('直接给我改代码吧');
  expect(submitted[0].viNote?.eventId).toBe('say_barge_send');
  expect(submitted[0].viNote?.heardBody.endsWith('…')).toBe(true);
  expect(earcons[0]).toBe('commit');
  expect(earcons).toContain('thinking_pulse');
  expect(voiceCallController.getSnapshot().phase).toBe('thinking');

  // Next bus_say cancels thinking_pulse immediately.
  voiceCallController.observeBusReplies('t_fd', [
    { eventId: 'say_after_pulse', seq: 25, phase: 'final_answer', text: '好的，马上改。' },
  ]);
  await Promise.resolve();
  const pulseCountAtSpeak = earcons.filter((e) => e === 'thinking_pulse').length;
  await new Promise((r) => setTimeout(r, 60));
  expect(earcons.filter((e) => e === 'thinking_pulse').length).toBe(pulseCountAtSpeak);
  unreg();
  voiceCallController.stop();

  // 5. Composer Option 2A: when busy and canInjectInTurn is true, Voice Mode prefers 'inject' and forwards voiceInterrupt.
  const followupSpy = vi.spyOn(api, 'followup').mockResolvedValue({
    mode: 'inject',
    task: { taskId: 'busy-voice-1' },
    dispatched: false,
  });
  voiceCallController.resetForTests();
  voiceCallController.setTestHooks({
    previewMode: true,
    previewSpeakMs: 5000,
    getPlaybackProgress: () => 0.4,
    transcribeAudio: async () => ({ text: '插话直接跳过前面的步骤' }),
  });

  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const busyTask = {
    taskId: 'busy-voice-1',
    projectId: 'orbit',
    title: 'Busy voice task',
    goal: 'Test inject preference',
    requiredCapability: 'code',
    preferredAdapter: 'agy',
    state: 'running',
    activeAttemptId: 'att-busy-1',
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
          task: busyTask,
          members: [],
          editing: null,
          busy: true,
          canInjectInTurn: true,
          onEditDone: () => {},
          machines: [],
          projects: [],
        }),
      ),
    );
  });

  await act(async () => host.querySelector('button.voice-call-btn').click());
  await act(async () => {
    voiceCallController.observeBusReplies('busy-voice-1', [
      { eventId: 'evt_busy_say_1', seq: 5, phase: 'commentary', text: '正在检查很长的一段日志输出。' },
    ]);
    await Promise.resolve();
  });
  await act(async () => {
    for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(voice);
    for (let i = 0; i < 12; i++) voiceCallController.feedTestPcmFrame(quiet);
    await new Promise((r) => setTimeout(r, 15));
  });

  expect(followupSpy).toHaveBeenCalledTimes(1);
  expect(followupSpy.mock.calls[0][1]).toMatchObject({
    message: '插话直接跳过前面的步骤',
    mode: 'inject',
    voiceMode: true,
    voiceInterrupt: {
      eventId: 'evt_busy_say_1',
    },
  });
  expect(followupSpy.mock.calls[0][1].voiceInterrupt.heardBody.endsWith('…')).toBe(true);
  followupSpy.mockRestore();

  // 6. ?preview=1 offline API supports interruptVoiceSay and followup(..., { voiceInterrupt }) purely in memory.
  const preview = createPreviewApi(Date.now());
  const boot = await preview.bootstrap();
  const targetTaskId = boot.activeTasks[0].taskId;
  const f1 = await preview.followup(targetTaskId, { message: '预览语音测试', voiceMode: true });
  const rawEvsBefore = await preview.getAttemptRaw(f1.attempt.attemptId, 0);
  const voiceSayEv = rawEvsBefore.events.find((e) => e.kind === 'acp.message_batch' && e.payload?.source === 'bus_say');
  expect(voiceSayEv).toBeDefined();
  const intRes = await preview.interruptVoiceSay(targetTaskId, {
    eventId: voiceSayEv.eventId,
    heardBody: '收到，已经记下…',
  });
  expect(intRes.ok).toBe(true);
  expect(intRes.eventId).toBe(voiceSayEv.eventId);
  const rawEvsAfter = await preview.getAttemptRaw(f1.attempt.attemptId, 0);
  const segsAfter = buildSegments(rawEvsAfter.events);
  const busSeg = segsAfter.find((s) => s.kind === 'busReply' && s.eventId === voiceSayEv.eventId);
  expect(busSeg).toMatchObject({ text: '收到，已经记下…', interrupted: true, phase: 'final_answer' });

  // Also exercise bundled followup(..., { voiceInterrupt }) in preview memory.
  const f2 = await preview.followup(targetTaskId, {
    message: '继续下一步',
    voiceMode: true,
    voiceInterrupt: { eventId: voiceSayEv.eventId, heardBody: '收到…' },
  });
  expect(f2.attempt).toBeDefined();
  const rawEvsAfter2 = await preview.getAttemptRaw(f1.attempt.attemptId, 0);
  const segsAfter2 = buildSegments(rawEvsAfter2.events);
  expect(segsAfter2.find((s) => s.kind === 'busReply' && s.eventId === voiceSayEv.eventId)).toMatchObject({
    text: '收到…',
    interrupted: true,
  });
});

test('VoiceCallController review regressions: recording/ASR playback lock, capture-bound interrupt/mode, synthesis-pending guard, manual bilingual replay, and NewThreadPage busy PA inject/steer', async () => {
  const makeTone = (amp, ms) => {
    const n = Math.round((16000 * ms) / 1000);
    const buf = new Float32Array(n);
    for (let i = 0; i < n; i++) buf[i] = amp * Math.sin((2 * Math.PI * 300 * i) / 16000);
    return buf;
  };
  const quiet = makeTone(0.0005, 80);
  const voice = makeTone(0.35, 80);

  const mockAudioCtx = () => ({
    sampleRate: 16000,
    state: 'running',
    createMediaStreamSource: () => ({ connect: vi.fn(), disconnect: vi.fn() }),
    createGain: () => ({ gain: { value: 0 }, connect: vi.fn(), disconnect: vi.fn() }),
    createScriptProcessor: () => ({ connect: vi.fn(), disconnect: vi.fn(), onaudioprocess: null }),
    close: vi.fn(),
  });

  store.setState({
    voiceSettings: {
      provider: 'native',
      hubNativeAvailable: true,
      hasApiKey: false,
      polishEnabled: false,
      ttsEnabled: true,
      ttsEndpointUrl: 'http://127.0.0.1:8766',
      ttsSpokenLang: 'ja-JP',
    },
  });

  // 1. Incoming replies during active recording & pending ASR MUST be deferred (never hijacking PCM capture
  //    or replacing the original interrupt target), dropped on valid send, and flushed on VAD ignore.
  const synthCalls = [];
  const wavSizes = [];
  const submitted = [];
  let releaseAsr = null;
  let nextAsrText = '直接继续改接口';

  voiceCallController.setTestHooks({
    previewMode: false,
    hasMicSupport: () => true,
    getUserMedia: async () => ({ getTracks: () => [{ stop: vi.fn() }] }),
    createAudioContext: mockAudioCtx,
    playEarcon: () => {},
    getPlaybackProgress: () => 0.45,
    synthesizeSpeech: async (req) => {
      synthCalls.push(req.input);
      return new Blob([new Uint8Array([1, 2, 3, 4])], { type: 'audio/wav' });
    },
    playAudioBlob: (_blob, signal) =>
      new Promise((resolve) => {
        signal.addEventListener('abort', () => resolve(), { once: true });
      }),
    transcribeAudio: async (blob) => {
      wavSizes.push(blob.size);
      if (releaseAsr === 'hold') {
        return await new Promise((resolve) => {
          releaseAsr = () => resolve({ text: nextAsrText });
        });
      }
      return { text: nextAsrText };
    },
  });

  let baselineSeq = 10;
  let unreg = voiceCallController.registerTarget({
    scopeKey: 'call:r2-1',
    taskId: 't_r2',
    isBusy: () => true,
    getBaselineSeq: () => baselineSeq,
    onSubmitUtterance: (text, _gen, viNote) => {
      submitted.push({ text, viNote });
    },
  });
  await voiceCallController.start('call:r2-1', [], baselineSeq);

  // Measure control WAV size for 6 loud frames + 12 quiet frames without interruption.
  nextAsrText = '嗯';
  for (let i = 0; i < 6; i++) voiceCallController.feedTestPcmFrame(voice);
  for (let i = 0; i < 12; i++) voiceCallController.feedTestPcmFrame(quiet);
  await new Promise((r) => setTimeout(r, 15));
  const controlWavSize = wavSizes[0];
  expect(controlWavSize).toBeGreaterThan(0);

  // Speak bubble A, then trigger VAD barge-in and keep speaking while bubble B arrives;
  // hold ASR pending while bubble C arrives.
  voiceCallController.observeBusReplies('t_r2', [
    { eventId: 'say_A', seq: 11, phase: 'final_answer', text: '这是第一条长播报内容，用来测试打断目标锁定。' },
  ]);
  baselineSeq = 11;
  await Promise.resolve();
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('say_A');

  releaseAsr = 'hold';
  nextAsrText = '直接继续改接口';
  for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(voice);
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();

  // Bubble B arrives MID-RECORDING -> must NOT start playing or clobber recording!
  const synthCountMidRec = synthCalls.length;
  voiceCallController.observeBusReplies('t_r2', [
    { eventId: 'say_B', seq: 12, phase: 'commentary', text: '录音期间到达的旧进展播报。' },
  ]);
  baselineSeq = 12;
  await Promise.resolve();
  expect(synthCalls.length).toBe(synthCountMidRec);
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();

  // Feed remaining 2 voice frames + silence to commit utterance into pending ASR.
  for (let i = 0; i < 2; i++) voiceCallController.feedTestPcmFrame(voice);
  for (let i = 0; i < 12; i++) voiceCallController.feedTestPcmFrame(quiet);
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().phase).toBe('transcribing');
  // Recording PCM length matches uninterrupted control recording (zero frames dropped by say_B).
  expect(wavSizes[1]).toBe(controlWavSize);

  // Bubble C arrives while ASR is pending -> must stay deferred!
  voiceCallController.observeBusReplies('t_r2', [
    { eventId: 'say_C', seq: 13, phase: 'final_answer', text: '转写期间到达的旧总结播报。' },
  ]);
  baselineSeq = 13;
  await Promise.resolve();
  expect(synthCalls.length).toBe(synthCountMidRec);

  // Resolve ASR as valid send -> original say_A is truncated (never say_B/say_C) and deferred B/C are discarded!
  releaseAsr();
  await new Promise((r) => setTimeout(r, 15));
  expect(submitted).toHaveLength(1);
  expect(submitted[0].viNote?.eventId).toBe('say_A');
  expect(synthCalls.length).toBe(synthCountMidRec);

  // Conversely, when a reply arrives during recording/ASR and utterance classifies as VAD 'ignore',
  // the deferred reply flushes and plays cleanly once ASR finishes!
  releaseAsr = 'hold';
  nextAsrText = '嗯';
  for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(voice);
  voiceCallController.observeBusReplies('t_r2', [
    { eventId: 'say_D', seq: 14, phase: 'final_answer', text: '忽略咳嗽后继续播放的回复。' },
  ]);
  baselineSeq = 14;
  for (let i = 0; i < 12; i++) voiceCallController.feedTestPcmFrame(quiet);
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();
  releaseAsr();
  await new Promise((r) => setTimeout(r, 15));
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('say_D');

  // 2a. Cancelled barge-in recording (toggleMute) MUST clear captured interrupt so a later utterance does NOT truncate say_D!
  for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(voice);
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();
  voiceCallController.toggleMute();
  voiceCallController.toggleMute();
  releaseAsr = null;
  nextAsrText = '这是一句全新的提问内容';
  for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(voice);
  for (let i = 0; i < 12; i++) voiceCallController.feedTestPcmFrame(quiet);
  await new Promise((r) => setTimeout(r, 15));
  expect(submitted).toHaveLength(2);
  expect(submitted[1].viNote).toBeUndefined();

  // 2b. Switching VAD -> PTT while ASR is pending MUST still classify the captured VAD cough under capture-time 'vad' mode!
  voiceCallController.observeBusReplies('t_r2', [
    { eventId: 'say_E', seq: 15, phase: 'final_answer', text: '测试切换输入模式期间的咳嗽过滤。' },
  ]);
  baselineSeq = 15;
  await Promise.resolve();
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('say_E');
  releaseAsr = 'hold';
  nextAsrText = '嗯';
  for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(voice);
  for (let i = 0; i < 12; i++) voiceCallController.feedTestPcmFrame(quiet);
  await Promise.resolve();
  voiceCallController.setInputMode('ptt');
  releaseAsr();
  await new Promise((r) => setTimeout(r, 15));
  expect(submitted).toHaveLength(2); // cough ignored despite live inputMode now being 'ptt'!
  unreg();
  voiceCallController.stop();

  // 3a & 3b. Synthesis-pending chunk 0 (audioStarted === false):
  //   (a) Interrupting before chunk 0 resolves yields zero fake 35% truncation (voiceInterrupt === undefined).
  //   (b) Newer reply preempting a synthesis-pending non-final progress reply aborts its fetch immediately and plays the new reply!
  voiceCallController.resetForTests();
  const pendingSynthAborts = [];
  const playedBodies = [];
  let releasePendingSynth = null;
  let holdFirstSynth = true;
  const submitted3 = [];

  voiceCallController.setTestHooks({
    previewMode: false,
    hasMicSupport: () => true,
    getUserMedia: async () => ({ getTracks: () => [{ stop: vi.fn() }] }),
    createAudioContext: mockAudioCtx,
    playEarcon: () => {},
    transcribeAudio: async () => ({ text: '跳过还没出声的那句' }),
    synthesizeSpeech: (req, signal) => {
      if (holdFirstSynth) {
        holdFirstSynth = false;
        return new Promise((resolve, reject) => {
          signal.addEventListener(
            'abort',
            () => {
              pendingSynthAborts.push(req.input);
              reject(new DOMException('aborted', 'AbortError'));
            },
            { once: true },
          );
          releasePendingSynth = () => resolve(new Blob([new Uint8Array([9, 9])], { type: 'audio/wav' }));
        });
      }
      playedBodies.push(req.input);
      return Promise.resolve(new Blob([new Uint8Array([1, 2, 3])], { type: 'audio/wav' }));
    },
    playAudioBlob: (_blob, signal) =>
      new Promise((resolve) => {
        signal.addEventListener('abort', () => resolve(), { once: true });
      }),
  });

  unreg = voiceCallController.registerTarget({
    scopeKey: 'call:r2-3',
    taskId: 't_r2_3',
    isBusy: () => true,
    onSubmitUtterance: (text, _gen, viNote) => submitted3.push({ text, viNote }),
  });
  await voiceCallController.start('call:r2-3', [], 0);
  voiceCallController.setInputMode('ptt');

  // 3a: Enqueue say_unstarted while chunk 0 synthesis is still pending -> speakingEventId stays null, PTT interrupt has NO voiceInterrupt!
  voiceCallController.observeBusReplies('t_r2_3', [
    { eventId: 'say_unstarted', seq: 1, phase: 'final_answer', text: '这段音频还在合成，尚未播放任何声音。' },
  ]);
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();
  voiceCallController.setPttPressed(true);
  for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(voice);
  voiceCallController.setPttPressed(false);
  voiceCallController.feedTestPcmFrame(quiet);
  await new Promise((r) => setTimeout(r, 15));
  expect(pendingSynthAborts).toHaveLength(1);
  expect(submitted3).toHaveLength(1);
  expect(submitted3[0].viNote).toBeUndefined();
  releasePendingSynth?.();

  // 3b: Preemption while non-final progress chunk 0 is still synthesizing -> aborts progress fetch immediately and plays newer reply!
  holdFirstSynth = true;
  voiceCallController.observeBusReplies('t_r2_3', [
    { eventId: 'prog_unstarted', seq: 2, phase: 'commentary', text: '慢速合成中的旧进展。' },
  ]);
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();
  voiceCallController.observeBusReplies('t_r2_3', [
    { eventId: 'final_fresh', seq: 3, phase: 'final_answer', text: '最新结果马上播放。' },
  ]);
  await new Promise((r) => setTimeout(r, 15));
  expect(pendingSynthAborts).toContain('慢速合成中的旧进展。');
  expect(playedBodies).toContain('最新结果马上播放。');
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('final_fresh');
  unreg();
  voiceCallController.stop();

  // 4. Manual bilingual replay via Segments preserves Chinese bodyText + Japanese spokenText + taskId when interrupted.
  voiceCallController.resetForTests();
  const submitted4 = [];
  voiceCallController.setTestHooks({
    previewMode: false,
    hasMicSupport: () => true,
    getUserMedia: async () => ({ getTracks: () => [{ stop: vi.fn() }] }),
    createAudioContext: mockAudioCtx,
    playEarcon: () => {},
    getPlaybackProgress: () => 0.45,
    transcribeAudio: async () => ({ text: '停下来换个做法' }),
    synthesizeSpeech: async () => new Blob([new Uint8Array([1, 2, 3, 4])], { type: 'audio/wav' }),
    playAudioBlob: (_blob, signal) =>
      new Promise((resolve) => {
        signal.addEventListener('abort', () => resolve(), { once: true });
      }),
  });
  unreg = voiceCallController.registerTarget({
    scopeKey: 'call:r2-4',
    taskId: 't_bi',
    isBusy: () => false,
    onSubmitUtterance: (text, _gen, viNote) => submitted4.push({ text, viNote }),
  });
  await voiceCallController.start('call:r2-4', [], 10);
  voiceCallController.setInputMode('ptt');

  const biSegs = buildSegments([
    {
      seq: 5,
      eventId: 'evt_bi_replay',
      streamId: 'task:t_bi',
      taskId: 't_bi',
      attemptId: 'att_bi',
      projectId: 'orbit',
      actorKind: 'agent',
      actorId: 'agent:hub',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      createdAt: 1700000000000,
      payload: {
        source: 'bus_say',
        phase: 'final_answer',
        text: '已经核对完配置，接下来准备重启服务。',
        spoken: '設定の確認が終わりました。これから再起動します。',
      },
    },
  ]);
  await act(async () => {
    root.render(createElement(Segments, { segs: biSegs, voiceMode: true }));
  });
  const playBtn = host.querySelector('button.say-voice-play');
  expect(playBtn).not.toBeNull();
  await act(async () => {
    playBtn.click();
    await Promise.resolve();
    await Promise.resolve();
  });
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('evt_bi_replay');

  voiceCallController.setPttPressed(true);
  for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(voice);
  voiceCallController.setPttPressed(false);
  voiceCallController.feedTestPcmFrame(quiet);
  await new Promise((r) => setTimeout(r, 15));

  expect(submitted4).toHaveLength(1);
  expect(submitted4[0].viNote?.eventId).toBe('evt_bi_replay');
  expect(submitted4[0].viNote?.heardBody).toContain('已经');
  expect(submitted4[0].viNote?.heardBody).not.toContain('設定');
  expect(submitted4[0].viNote?.heardSpoken).toContain('設定');
  unreg();
  voiceCallController.stop();

  // 5. NewThreadPage in busy PA mode: unchanged runtime -> mode='inject' omitting runtime fields;
  //    changed adapter -> mode='steer' carrying explicit runtime override.
  voiceCallController.resetForTests();
  voiceCallController.setTestHooks({
    previewMode: true,
    transcribeAudio: async () => ({ text: '语音从新建页插话到忙碌助手' }),
  });

  const paBoot = {
    workspaceName: 'Orbit',
    snapshotSeq: 10,
    projects: [],
    machines: [
      {
        machineId: 'hub-node',
        displayAlias: 'hub-node',
        status: 'online',
        transportMode: 'local_ws',
        agents: [
          { adapter: 'agy', state: 'ready', enabled: true },
          { adapter: 'codex', state: 'ready', enabled: true },
        ],
      },
    ],
    activeTasks: [],
    openInboxItems: [],
    setup: { currentMachineId: 'hub-node' },
  };
  const busyPaTimeline = {
    snapshotSeq: 42,
    task: {
      taskId: 'hebi8',
      projectId: '_pa',
      title: 'Hebi8',
      goal: '',
      requiredCapability: 'chat',
      preferredAdapter: 'agy',
      state: 'running',
      activeAttemptId: 'att_pa_1',
      openAnnotationCount: 0,
      deliveryCount: 0,
      queuedInputCount: 0,
      workerCount: 0,
      version: 1,
      readyVersion: 1,
      createdAt: Date.now(),
      updatedAt: Date.now(),
    },
    attempts: [{ attemptId: 'att_pa_1', machineId: 'hub-node', adapter: 'agy', state: 'running' }],
    events: [],
    pendingInputs: [],
    inTurnInputs: [],
    approvals: [],
    runtimeConfig: {},
  };

  const getMainSpy = vi.spyOn(api, 'getHebi8Main').mockResolvedValue({ task: busyPaTimeline.task });
  const getTlSpy = vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(busyPaTimeline);
  const followupPaSpy = vi.spyOn(api, 'followup').mockResolvedValue({
    mode: 'inject',
    task: busyPaTimeline.task,
    dispatched: false,
  });

  // 5a: Unchanged machine/adapter/config & no refIds -> mode='inject', omits runtime fields.
  const qc5a = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  await act(async () => {
    root.render(
      createElement(
        QueryClientProvider,
        { client: qc5a },
        createElement(NewThreadPage, { boot: paBoot, mode: 'pa', initialMachineId: 'hub-node', initialAdapter: 'agy' }),
      ),
    );
  });
  await act(async () => host.querySelector('button.voice-call-btn').click());
  await act(async () => {
    for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(voice);
    for (let i = 0; i < 12; i++) voiceCallController.feedTestPcmFrame(quiet);
    await new Promise((r) => setTimeout(r, 25));
  });
  expect(followupPaSpy).toHaveBeenCalledTimes(1);
  expect(followupPaSpy.mock.calls[0][0]).toBe('hebi8');
  expect(followupPaSpy.mock.calls[0][1]).toMatchObject({
    message: '语音从新建页插话到忙碌助手',
    mode: 'inject',
    voiceMode: true,
  });
  expect(followupPaSpy.mock.calls[0][1].machineId).toBeUndefined();
  expect(followupPaSpy.mock.calls[0][1].adapter).toBeUndefined();
  expect(followupPaSpy.mock.calls[0][1].config).toBeUndefined();
  expect(followupPaSpy.mock.calls[0][1].explicitFullPermission).toBeUndefined();

  // 5b: Changed adapter (codex vs running agy) -> mode='steer' with explicit adapter override.
  voiceCallController.stop();
  followupPaSpy.mockClear();
  const qc5b = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  await act(async () => {
    root.render(
      createElement(
        QueryClientProvider,
        { client: qc5b },
        createElement(NewThreadPage, { boot: paBoot, mode: 'pa', initialMachineId: 'hub-node', initialAdapter: 'codex' }),
      ),
    );
  });
  await act(async () => host.querySelector('button.voice-call-btn').click());
  await act(async () => {
    for (let i = 0; i < 4; i++) voiceCallController.feedTestPcmFrame(voice);
    for (let i = 0; i < 12; i++) voiceCallController.feedTestPcmFrame(quiet);
    await new Promise((r) => setTimeout(r, 25));
  });
  expect(followupPaSpy).toHaveBeenCalledTimes(1);
  expect(followupPaSpy.mock.calls[0][1]).toMatchObject({
    message: '语音从新建页插话到忙碌助手',
    mode: 'steer',
    voiceMode: true,
    adapter: 'codex',
  });

  getMainSpy.mockRestore();
  getTlSpy.mockRestore();
  followupPaSpy.mockRestore();

  // 6. Mid-bubble sentence-1 synthesis wait preemption: when chunk 0 already finished playing
  //    (audioStarted=true) and chunk 1 synthesis is still pending (currentChunkStarted=false),
  //    arriving bus_say immediately aborts pending chunk 1 synthesis and aborts prefetches on exit.
  voiceCallController.resetForTests();
  store.getState().setVoiceSettings({
    provider: 'external',
    endpointUrl: 'http://127.0.0.1:8765',
    ttsEnabled: true,
    ttsEndpointUrl: 'http://127.0.0.1:8766',
    ttsModel: 'tts-1',
    ttsVoice: 'assistant-ja',
    ttsSpokenLang: 'ja-JP',
  });
  const abortedChunks = [];
  const playedInputs = [];
  let releaseSecondChunk = null;
  voiceCallController.setTestHooks({
    previewMode: false,
    hasMicSupport: () => true,
    getUserMedia: async () => ({ getTracks: () => [{ stop() {} }] }),
    createAudioContext: () => ({
      state: 'running',
      sampleRate: 16000,
      destination: {},
      createMediaStreamSource: () => ({ connect() {}, disconnect() {} }),
      createGain: () => ({ gain: { value: 0 }, connect() {}, disconnect() {} }),
      createScriptProcessor: () => ({ connect() {}, disconnect() {}, onaudioprocess: null }),
      close: async () => {},
    }),
    synthesizeSpeech: (req, sig) =>
      new Promise((resolve) => {
        sig?.addEventListener('abort', () => {
          abortedChunks.push(req.input);
        }, { once: true });
        if (req.input.includes('二番目')) {
          releaseSecondChunk = () => resolve(new Blob([new Uint8Array([1, 2, 3])], { type: 'audio/wav' }));
          return;
        }
        resolve(new Blob([new Uint8Array([1, 2, 3])], { type: 'audio/wav' }));
      }),
    playAudioBlob: async () => {
      playedInputs.push('chunk');
    },
  });
  const unregister6 = voiceCallController.registerTarget({
    scopeKey: 'preempt-wait-scope',
    taskId: 'tsk_preempt_wait',
    isBusy: () => true,
    onSubmitUtterance: async () => {},
  });
  await voiceCallController.start('preempt-wait-scope', [], 10);
  voiceCallController.observeBusReplies('tsk_preempt_wait', [
    {
      eventId: 'evt_prog_wait_1',
      seq: 11,
      text: '正在排查两个子模块。',
      spoken: '最初の確認が終わったよ。二番目の長い合成を待っているところだよ。',
      phase: 'commentary',
    },
  ]);
  await new Promise((r) => setTimeout(r, 25));
  expect(typeof releaseSecondChunk).toBe('function');
  // Chunk 0 finished playing; chunk 1 is currently blocked in synthesis (currentChunkStarted === false).
  voiceCallController.observeBusReplies('tsk_preempt_wait', [
    {
      eventId: 'evt_prog_wait_2',
      seq: 12,
      text: '已完成定位。',
      spoken: '原因が特定できたよ。',
      phase: 'final_answer',
    },
  ]);
  await new Promise((r) => setTimeout(r, 30));
  expect(abortedChunks.some((s) => s.includes('二番目'))).toBe(true);
  expect(playedInputs.length).toBe(2);
  unregister6();
  voiceCallController.resetForTests();
});
