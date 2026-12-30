// @vitest-environment happy-dom
import { act, createElement, useRef, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { VoiceInputButton, insertTranscriptAtSelection } from '../src/session/VoiceInputButton';
import { mergeWebkitResultSegments, voiceDictationController } from '../src/lib/voiceDictation';
import { composerDrafts } from '../src/lib/drafts';
import { api } from '../src/lib/api';
import { SettingsGeneralSection } from '../src/pages/settings/SettingsGeneralSection';
import { SettingsAudioSection } from '../src/pages/settings/SettingsAudioSection';
import { ORBIT_LOCALE_KEY, useWorkbenchStore as store } from '../src/store/useWorkbenchStore';
import { createFakeRecognition } from './support/voiceCallHarness.mjs';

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
  delete window.__ORBIT_IOS_SHELL__;
  delete window.webkit;
  vi.restoreAllMocks();
});

function Harness({ initial = '', scopeKey = 't1', persistentDraftKey, disabled = false, recognitionFactory }) {
  const [val, setVal] = useState(initial);
  const taRef = useRef(null);
  return createElement(
    'div',
    null,
    createElement('textarea', { ref: taRef, value: val, onChange: (e) => setVal(e.target.value) }),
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
  await act(async () => { root.render(createElement(Harness, { initial: '' })); });
  expect(host.querySelector('button[aria-label="语音输入"]')).toBeNull();
});

test('VoiceInputButton streams interim and final results into draft at cursor without auto-sending', async () => {
  const rec = createFakeRecognition();
  await act(async () => { root.render(createElement(Harness, { initial: 'hello world', recognitionFactory: () => rec })); });
  const ta = host.querySelector('textarea');
  ta.setSelectionRange(5, 5);

  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  expect(rec.start).toHaveBeenCalledTimes(1);
  expect(rec.continuous).toBe(true);
  expect(rec.interimResults).toBe(true);
  expect(rec.lang).toBe('zh-CN');

  await act(async () => { rec.onresult({ results: [{ isFinal: false, length: 1, 0: { transcript: 'Orbit' } }] }); });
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

  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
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
  await act(async () => { root.render(createElement(Harness, { initial: '', recognitionFactory: () => rec })); });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());

  await act(async () => {
    rec.onresult({
      results: [
        { isFinal: false, length: 1, 0: { transcript: '第一句' } },
        { isFinal: false, length: 1, 0: { transcript: '末尾未定稿' } },
      ],
    });
  });
  expect(host.querySelector('textarea').value).toBe('第一句末尾未定稿');

  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  await act(async () => {
    rec.onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: '第一句，' } }] });
    rec.onend();
  });
  expect(host.querySelector('textarea').value).toBe('第一句，末尾未定稿');
});

test('VoiceInputButton cancel restores original draft and ephemeral unmount aborts recognition', async () => {
  const rec1 = createFakeRecognition();
  await act(async () => { root.render(createElement(Harness, { initial: '原草稿', scopeKey: 't1', recognitionFactory: () => rec1 })); });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => { rec1.onresult({ results: [{ isFinal: false, length: 1, 0: { transcript: '临时内容' } }] }); });
  expect(host.querySelector('textarea').value).toBe('原草稿临时内容');

  await act(async () => { window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true })); });
  expect(rec1.abort).toHaveBeenCalledTimes(1);
  expect(host.querySelector('textarea').value).toBe('原草稿');

  const rec2 = createFakeRecognition();
  await act(async () => { root.render(createElement(Harness, { initial: '会话一', scopeKey: 't1', recognitionFactory: () => rec2 })); });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => { root.render(createElement(Harness, { initial: '会话二', scopeKey: 't2', recognitionFactory: () => rec2 })); });
  expect(rec2.abort).toHaveBeenCalledTimes(1);
});

test('VoiceInputButton survives session switch with persistentDraftKey and disabled loading states without dropping mic', async () => {
  const rec = createFakeRecognition();
  composerDrafts.set('task-a', { text: '草稿A：', refIds: [] });

  await act(async () => {
    root.render(createElement(Harness, { key: 'task-a:draft', initial: '草稿A：', scopeKey: 'task-a:draft', persistentDraftKey: 'task-a', recognitionFactory: () => rec }));
  });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());

  await act(async () => {
    root.render(createElement(Harness, { key: 'task-a:draft', initial: '草稿A：', scopeKey: 'task-a:draft', persistentDraftKey: 'task-a', disabled: true, recognitionFactory: () => rec }));
  });
  expect(rec.abort).not.toHaveBeenCalled();

  await act(async () => {
    root.render(createElement(Harness, { key: 'task-b:draft', initial: '会话B', scopeKey: 'task-b:draft', persistentDraftKey: 'task-b', recognitionFactory: () => createFakeRecognition() }));
  });
  expect(rec.abort).not.toHaveBeenCalled();

  await act(async () => { rec.onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: '后台跨会话写入' } }] }); });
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
    desktopSpeechProbe: async () => ({ available: true, engine: 'apple_native', supportsContextualStrings: true, platform: 'darwin' }),
    desktopSpeechStarter: async ({ onEvent }) => {
      capturedOnEvent = onEvent;
      return { sessionId: 'sp_1', stop: stopSpy, cancel: cancelSpy };
    },
  });

  await act(async () => { root.render(createElement(Harness, { initial: '前文：', scopeKey: 'desk-1' })); });
  await act(async () => { await Promise.resolve(); });

  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  expect(host.querySelector('.voice-bar')?.getAttribute('data-voice-phase')).toBe('starting');
  expect(host.querySelector('.voice-rec-dot')).toBeNull();
  expect(host.textContent).toContain('正在准备麦克风');

  await act(async () => host.querySelector('button[aria-label="取消听写"]').click());
  expect(cancelSpy).toHaveBeenCalledTimes(1);
  expect(host.querySelector('.voice-bar')).toBeNull();

  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => { capturedOnEvent({ type: 'listening', engine: 'apple_native' }); });
  expect(host.querySelector('.voice-bar')?.getAttribute('data-voice-phase')).toBe('listening');
  expect(host.querySelector('.voice-rec-dot')).not.toBeNull();

  await act(async () => {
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
  const transcribeSpy = vi.fn(async (_blob, opts) => ({ text: opts.provider === 'native' ? '原生黑笔8' : '外置黑笔8' }));
  const polishSpy = vi.fn(async ({ text }) => ({ text: text.replace('黑笔8', 'Hebi8') }));
  const recorderStopSpy = vi.fn(async () => ({
    blob: new Blob([new Uint8Array([1, 2, 3])], { type: 'audio/wav' }),
    durationMs: 400,
    usedBareFallback: false,
    sampleCount: 6400,
  }));

  voiceDictationController.setTestHooks({
    hasRecorderSupport: () => true,
    audioRecorderFactory: async () => ({ stop: recorderStopSpy, cancel: vi.fn(), isUsedBareFallback: () => false }),
    transcribeAudio: transcribeSpy,
    polishAudioText: polishSpy,
  });

  store.setState({
    voiceSettings: {
      provider: 'native', hubNativeAvailable: true, hasApiKey: false, polishEnabled: true,
      polishEndpointUrl: 'http://127.0.0.1:11434/v1/chat/completions',
    },
  });

  await act(async () => { root.render(createElement(Harness, { key: 'hub-wav', initial: '测试 ', scopeKey: 'hub-wav' })); });
  expect(host.querySelector('button[aria-label="语音输入"]')).not.toBeNull();
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  expect(host.querySelector('.voice-bar')?.getAttribute('data-voice-phase')).toBe('listening');
  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  expect(transcribeSpy).toHaveBeenCalledTimes(1);
  expect(transcribeSpy.mock.calls[0][1].provider).toBe('native');
  expect(polishSpy).toHaveBeenCalledTimes(1);
  expect(host.querySelector('textarea').value).toBe('测试 原生Hebi8');

  polishSpy.mockRejectedValueOnce(new Error('polish offline'));
  const rec = createFakeRecognition();
  await act(async () => { root.render(createElement(Harness, { key: 'webkit-polish', initial: '', scopeKey: 'webkit-polish', recognitionFactory: () => rec })); });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => { rec.onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: '保留原始文本' } }] }); });
  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  await act(async () => { rec.onend(); });
  expect(host.querySelector('textarea').value).toBe('保留原始文本');
  expect(store.getState().toast?.text).toContain('已保留原文');

  polishSpy.mockResolvedValueOnce({ text: '外置Hebi8' });
  store.setState({
    voiceSettings: { provider: 'external', hubNativeAvailable: false, endpointUrl: 'http://127.0.0.1:8000', hasApiKey: true, polishEnabled: true },
  });
  await act(async () => { root.render(createElement(Harness, { key: 'ext-wav', initial: '', scopeKey: 'ext-wav' })); });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  expect(transcribeSpy).toHaveBeenCalledTimes(2);
  expect(transcribeSpy.mock.calls[1][1].provider).toBe('external');
  expect(host.querySelector('textarea').value).toBe('外置Hebi8');
});

test('VoiceInputButton in ?preview=1 mode simulates dictation purely in-memory with zero external calls', async () => {
  const fetchSpy = vi.spyOn(globalThis, 'fetch');
  const gumSpy = vi.fn();
  Object.defineProperty(navigator, 'mediaDevices', { configurable: true, value: { getUserMedia: gumSpy } });
  voiceDictationController.setTestHooks({ previewMode: true, previewDelayMs: 0 });

  await act(async () => { root.render(createElement(Harness, { initial: '', scopeKey: 'preview-1' })); });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
  expect(host.querySelector('textarea').value).toContain('hebi8-Orbit');
  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  expect(fetchSpy).not.toHaveBeenCalled();
  expect(gumSpy).not.toHaveBeenCalled();
});

test('VoiceInputButton surfaces permission error toast and resets cleanly', async () => {
  const rec = createFakeRecognition();
  await act(async () => { root.render(createElement(Harness, { initial: '', recognitionFactory: () => rec })); });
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

  await act(async () => { root.render(createElement(Harness, { initial: '草稿：', recognitionFactory: () => recs[idx++] })); });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  expect(recs[0].lang).toBe('zh-CN');

  await act(async () => { recs[0].onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: '你好' } }] }); });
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

  await act(async () => { recs[1].onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: '世界' } }] }); });
  expect(host.querySelector('textarea').value).toBe('草稿：你好世界');

  await act(async () => langBtn.click());
  expect(recs[1].abort).toHaveBeenCalledTimes(1);
  expect(recs[2].start).toHaveBeenCalledTimes(1);
  expect(recs[2].lang).toBe('en-US');
  expect(langBtn.textContent).toBe('EN');

  await act(async () => { recs[2].onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: 'hello' } }] }); });
  expect(host.querySelector('textarea').value).toBe('草稿：你好世界hello');

  await act(async () => host.querySelector('button[aria-label="取消听写"]').click());
  expect(recs[2].abort).toHaveBeenCalledTimes(1);
  expect(host.querySelector('textarea').value).toBe('草稿：');
});

test('SettingsGeneralSection switches orbitLocale and SettingsAudioSection switches voice provider, Polish, and TTS endpoint/model/voice/language', async () => {
  const updateSpy = vi.spyOn(api, 'updateVoiceSettings').mockImplementation(async (patch) => ({
    provider: 'native',
    hubNativeAvailable: true,
    hasApiKey: false,
    polishEnabled: false,
    ttsEnabled: true,
    ...patch,
  }));

  await act(async () => {
    root.render(createElement('div', null,
      createElement(SettingsGeneralSection, {
        workspaceName: 'Orbit',
        discoveryId: 'disc-1',
        inDesktop: false,
        hasCurrentClient: false,
        onRefreshAll: vi.fn(),
        onCopyValue: vi.fn(),
      }),
      createElement(SettingsAudioSection, {
        voiceSettings: {
          provider: 'native', hubNativeAvailable: true, hasApiKey: false, polishEnabled: false,
          ttsEnabled: true, ttsEndpointUrl: '', ttsModel: '', ttsVoice: '', ttsSpokenLang: '',
        },
        onRefreshAll: vi.fn(),
      }),
    ));
  });

  const group = host.querySelector('[role="group"][aria-label="语言与语音"]');
  const buttons = [...group.querySelectorAll('button')];
  expect(buttons.map((b) => b.textContent)).toEqual(['简体中文', '日本語', 'English']);
  expect(buttons[0].getAttribute('aria-pressed')).toBe('true');

  await act(async () => buttons[2].click());
  expect(store.getState().orbitLocale).toBe('en-US');
  expect(localStorage.getItem(ORBIT_LOCALE_KEY)).toBe('en-US');
  expect(document.documentElement.lang).toBe('en-US');

  const engineGroup = host.querySelector('[role="group"][aria-label="听写引擎"]');
  await act(async () => [...engineGroup.querySelectorAll('button')].find((b) => b.textContent === '外置兼容服务').click());
  expect(updateSpy).toHaveBeenCalledWith({ provider: 'external' });

  await act(async () => host.querySelector('button[role="switch"][aria-labelledby="voice-polish-label"]').click());
  expect(updateSpy).toHaveBeenCalledWith({ polishEnabled: true });

  const langGroup = host.querySelector('[role="group"][aria-label="口语播报语言"]');
  await act(async () => [...langGroup.querySelectorAll('button')].find((b) => b.textContent === '日本語').click());
  expect(updateSpy).toHaveBeenCalledWith({ ttsSpokenLang: 'ja-JP' });

  const ttsCard = host.querySelector('[aria-label="语音播报与纯语音模式配置"]');
  const inputs = ttsCard.querySelectorAll('input');
  const setInput = (el, val) => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(el, val);
    el.dispatchEvent(new Event('input', { bubbles: true }));
  };
  await act(async () => {
    setInput(inputs[0], 'http://127.0.0.1:8766');
    setInput(inputs[1], 'Irodori-TTS-v4.1-Small-MF-fp16');
    setInput(inputs[2], 'assistant-ja');
  });
  await act(async () => [...ttsCard.querySelectorAll('button')].find((b) => b.textContent.includes('保存语音播报配置')).click());
  expect(updateSpy).toHaveBeenCalledWith({
    ttsEnabled: true,
    ttsEndpointUrl: 'http://127.0.0.1:8766',
    ttsModel: 'Irodori-TTS-v4.1-Small-MF-fp16',
    ttsVoice: 'assistant-ja',
  });
});

test('VoiceInputButton preserves unconsumed selection on locale switch and rebases cancel snapshot after manual edit', async () => {
  const recs1 = [createFakeRecognition(), createFakeRecognition()];
  let i1 = 0;
  await act(async () => { root.render(createElement(Harness, { initial: '甲旧乙', recognitionFactory: () => recs1[i1++] })); });
  const ta1 = host.querySelector('textarea');
  ta1.setSelectionRange(1, 2);
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => host.querySelector('button.voice-bar-btn.is-lang').click());
  expect(recs1[0].abort).toHaveBeenCalledTimes(1);
  expect(recs1[1].lang).toBe('ja-JP');
  await act(async () => { recs1[1].onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: '新' } }] }); });
  expect(ta1.value).toBe('甲新乙');
  await act(async () => host.querySelector('button[aria-label="取消听写"]').click());

  store.setState({ orbitLocale: 'zh-CN' });
  const recs2 = [createFakeRecognition(), createFakeRecognition()];
  let i2 = 0;
  await act(async () => { root.render(createElement(Harness, { key: 't2', initial: '初始', scopeKey: 't2', recognitionFactory: () => recs2[i2++] })); });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => { recs2[0].onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: '语音' } }] }); });
  const ta2 = host.querySelector('textarea');
  expect(ta2.value).toBe('初始语音');
  const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
  await act(async () => {
    setter.call(ta2, '初始语音手改');
    ta2.dispatchEvent(new Event('input', { bubbles: true }));
  });
  await act(async () => { window.dispatchEvent(new StorageEvent('storage', { key: ORBIT_LOCALE_KEY, newValue: 'en-US' })); });
  expect(recs2[0].abort).toHaveBeenCalledTimes(1);
  expect(recs2[1].start).toHaveBeenCalledTimes(1);
  expect(recs2[1].lang).toBe('en-US');
  expect(host.querySelector('button.voice-bar-btn.is-lang').textContent).toBe('EN');

  await act(async () => { recs2[1].onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: 'ok' } }] }); });
  expect(ta2.value).toBe('初始语音手改ok');
  await act(async () => host.querySelector('button[aria-label="取消听写"]').click());
  expect(ta2.value).toBe('初始语音手改');
});

test('mergeWebkitResultSegments preserves repeated trailing words and avoids duplicating merged middle segments', () => {
  const mkResults = (items) => items.map(([text, isFinal]) => ({ isFinal, length: 1, 0: { transcript: text } }));
  const cases = [
    [['再检查一次', '再'], [['再检查一次，', true]], ['再检查一次，', '再']],
    [['甲', '乙', '丙'], [['甲乙', true]], ['甲乙', '丙']],
    [['甲', '乙', '丙'], [['甲乙', true], ['丙', false]], ['甲乙', '丙']],
    [['hello', 'world'], [['Hello, world!', true]], ['Hello, world!']],
    [['我想说谢谢', '谢谢'], [['我想说，谢谢。', true]], ['我想说，谢谢。', '谢谢']],
    [['今天先改代码', '明天发版'], [['今天，先改代码，明天发版。', true]], ['今天，先改代码，明天发版。']],
  ];
  for (const [prev, incoming, want] of cases) {
    const merged = mergeWebkitResultSegments(prev.map((text) => ({ text, isFinal: false })), mkResults(incoming));
    expect(merged.map((s) => s.text)).toEqual(want);
  }
});

test('starting dictation in session B while session A is polishing does not roll back session A draft', async () => {
  let resolvePolishA;
  const recA = createFakeRecognition();
  const recB = createFakeRecognition();

  store.setState({
    voiceSettings: {
      provider: 'native', hubNativeAvailable: false, hasApiKey: false, polishEnabled: true,
      polishEndpointUrl: 'http://127.0.0.1:11434/v1/chat/completions',
    },
  });
  voiceDictationController.setTestHooks({ polishAudioText: () => new Promise((r) => { resolvePolishA = r; }) });

  composerDrafts.set('task-a', { text: '原A：', refIds: [] });
  await act(async () => {
    root.render(createElement(Harness, { key: 'task-a:draft', initial: '原A：', scopeKey: 'task-a:draft', persistentDraftKey: 'task-a', recognitionFactory: () => recA }));
  });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => { recA.onresult({ results: [{ isFinal: true, length: 1, 0: { transcript: '黑笔8' } }] }); });
  composerDrafts.set('task-a', { text: '原A：黑笔8', refIds: [] });

  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  await act(async () => { recA.onend(); });
  expect(voiceDictationController.getSnapshot().phase).toBe('polishing');

  await act(async () => {
    root.render(createElement(Harness, { key: 'task-b:draft', initial: '会话B', scopeKey: 'task-b:draft', persistentDraftKey: 'task-b', recognitionFactory: () => recB }));
  });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  expect(recB.start).not.toHaveBeenCalled();
  expect(composerDrafts.get('task-a').text).toBe('原A：黑笔8');

  await act(async () => { resolvePolishA({ text: 'Hebi8' }); await Promise.resolve(); });
  expect(composerDrafts.get('task-a').text).toBe('原A：Hebi8');
  expect(voiceDictationController.getSnapshot().phase).toBe('idle');
});

test('manual edits made while WAV transcription is pending are preserved alongside the transcribed text', async () => {
  let resolveTranscribe;
  voiceDictationController.setTestHooks({
    hasRecorderSupport: () => true,
    audioRecorderFactory: async () => ({
      stop: async () => ({ blob: new Blob([new Uint8Array([1, 2, 3])], { type: 'audio/wav' }), durationMs: 300, usedBareFallback: false, sampleCount: 4800 }),
      cancel: vi.fn(),
      isUsedBareFallback: () => false,
    }),
    transcribeAudio: () => new Promise((r) => { resolveTranscribe = r; }),
    polishAudioText: async ({ text }) => ({ text: text.replace('黑笔8', 'Hebi8') }),
  });

  store.setState({
    voiceSettings: { provider: 'external', hubNativeAvailable: false, endpointUrl: 'http://127.0.0.1:8000', hasApiKey: false, polishEnabled: true },
  });

  await act(async () => { root.render(createElement(Harness, { key: 'wav-edit', initial: '原文', scopeKey: 'wav-edit' })); });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  expect(voiceDictationController.getSnapshot().phase).toBe('transcribing');

  const ta = host.querySelector('textarea');
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set.call(ta, '原文补充');
    ta.dispatchEvent(new Event('input', { bubbles: true }));
  });
  expect(ta.value).toBe('原文补充');

  await act(async () => {
    resolveTranscribe({ text: '黑笔8完成' });
    await Promise.resolve();
    await Promise.resolve();
  });
  expect(ta.value).toBe('原文补充Hebi8完成');
});

test('iOS shell bypasses webkitSpeechRecognition and routes native dictation directly to hub_native_wav', async () => {
  window.__ORBIT_IOS_SHELL__ = true;
  const webkitCtorSpy = vi.fn(() => createFakeRecognition());
  window.webkitSpeechRecognition = webkitCtorSpy;

  const transcribeSpy = vi.fn(async () => ({ text: 'iOS原生听写' }));
  voiceDictationController.setTestHooks({
    hasRecorderSupport: () => true,
    audioRecorderFactory: async () => ({
      stop: async () => ({
        blob: new Blob([new Uint8Array([1, 2, 3])], { type: 'audio/wav' }),
        durationMs: 320,
        usedBareFallback: false,
        sampleCount: 5120,
      }),
      cancel: vi.fn(),
      isUsedBareFallback: () => false,
    }),
    transcribeAudio: transcribeSpy,
  });

  store.setState({
    voiceSettings: { provider: 'native', hubNativeAvailable: true, hasApiKey: false, polishEnabled: false },
  });

  await act(async () => { root.render(createElement(Harness, { key: 'ios-wav', initial: '前缀 ', scopeKey: 'ios-wav' })); });
  await act(async () => host.querySelector('button[aria-label="语音输入"]').click());
  expect(webkitCtorSpy).not.toHaveBeenCalled();
  expect(voiceDictationController.getSnapshot().engine).toBe('hub_native_wav');

  await act(async () => host.querySelector('button[aria-label="完成听写"]').click());
  expect(transcribeSpy).toHaveBeenCalledTimes(1);
  expect(transcribeSpy.mock.calls[0][1].provider).toBe('native');
  expect(host.querySelector('textarea').value).toBe('前缀 iOS原生听写');
});
