// @vitest-environment happy-dom
import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { Composer } from '../src/session/Composer';
import { voiceDictationController } from '../src/lib/voiceDictation';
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
import { SessionConversation } from '../src/session/SessionConversation';
import { Turn, isEmptyVoicePrewarmAttempt } from '../src/session/Turn';
import {
  VoiceCallBar,
  VoiceCallButton,
  extractBusReplyCandidates,
} from '../src/session/VoiceCallControls';
import { composerDrafts } from '../src/lib/drafts';
import { api } from '../src/lib/api';
import { createPreviewApi } from '../src/preview/api';
import { NewThreadPage } from '../src/pages/NewThreadPage';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';
import {
  LOUD_FRAME,
  QUIET_FRAME,
  VOICE_FRAME,
  createFakeRecognition,
  createMockAudioContext,
  createVoiceCallHarness,
  feedFrames,
  feedPttUtterance,
  feedUtterance,
  setVoiceSettings,
} from './support/voiceCallHarness.mjs';

let host, root;
globalThis.IS_REACT_ACT_ENVIRONMENT = true;

beforeEach(() => {
  localStorage.clear();
  voiceDictationController.resetForTests();
  voiceCallController.resetForTests();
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

test('voiceCall pure helpers strip markdown/code, split sentences, classify VAD/PTT utterances, and detect TTS routing', () => {
  const md = '先看结论。\n```ts\nconst secret = 123;\n```\n第二句在这里！\n| a | b |\n| - | - |\n详情见 [文档](https://example.com)。';
  const cleaned = stripSpeakableMarkdown(md);
  expect(cleaned).not.toContain('const secret');
  expect(cleaned).not.toContain('https://example.com');
  expect(cleaned).toContain('先看结论');
  expect(cleaned).toContain('文档');
  expect(splitSpokenSentences(md)).toEqual(['先看结论。', '第二句在这里！', '详情见 文档。']);
  const revisedSay = stripSpeakableMarkdown('~~初判耗时 10~20s 的钥匙串锁~~ → 查证是 agy -p 触发了登录。');
  expect(revisedSay).not.toContain('初判');
  expect(revisedSay).toContain('查证是 agy -p 触发了登录。');
  expect(stripSpeakableMarkdown('~~整句划掉兜底~~')).toBe('整句划掉兜底');

  for (const [raw, mode, want] of [
    ['嗯', 'vad', 'ignore'], ['好的', 'vad', 'ignore'], ['ok hi', 'vad', 'ignore'],
    ['停', 'vad', 'stop_tts'], ['别说了！', 'vad', 'stop_tts'], ['Stop.', 'vad', 'stop_tts'], ['止めて', 'vad', 'stop_tts'],
    ['帮我查一下日志', 'vad', 'send'], ['check the build now', 'vad', 'send'],
    ['好的', 'ptt', 'send'], ['stop', 'ptt', 'stop_tts'],
  ]) {
    expect(classifyVoiceUtterance(raw, mode).action).toBe(want);
  }

  expect(canUseExternalTts(null)).toBe(false);
  expect(canUseExternalTts({ provider: 'native', hubNativeAvailable: true, hasApiKey: false, polishEnabled: false, ttsEnabled: true })).toBe(false);
  expect(canUseExternalTts({ provider: 'native', hubNativeAvailable: true, hasApiKey: false, polishEnabled: false, ttsEnabled: true, ttsEndpointUrl: 'http://127.0.0.1:8766' })).toBe(true);
  expect(canUseExternalTts({ provider: 'external', hubNativeAvailable: false, endpointUrl: 'http://127.0.0.1:8000', hasApiKey: false, polishEnabled: false, ttsEnabled: true })).toBe(true);
  expect(canUseExternalTts({ provider: 'native', hubNativeAvailable: true, hasApiKey: false, polishEnabled: false, ttsEnabled: false, ttsEndpointUrl: 'http://127.0.0.1:8766' })).toBe(false);
});

test('VoiceVadEngine preserves 240ms pre-roll, slices 440ms clauses, commits after 1400ms EOT silence, and triggers <35ms barge-in', () => {
  const vad = new VoiceVadEngine();
  for (let i = 0; i < 4; i++) {
    expect(vad.pushFrame({ samples: QUIET_FRAME, isSpeaking: false, mode: 'vad', pttPressed: false }).utterance).toBeNull();
  }
  for (let i = 0; i < 4; i++) {
    vad.pushFrame({ samples: VOICE_FRAME, isSpeaking: false, mode: 'vad', pttPressed: false });
  }
  let clause = null;
  let clauseFrameIdx = -1;
  let turnEndIdx = -1;
  for (let i = 0; i < 22; i++) {
    const r = vad.pushFrame({ samples: QUIET_FRAME, isSpeaking: false, mode: 'vad', pttPressed: false });
    if (r.clause && !clause) { clause = r.clause; clauseFrameIdx = i; }
    if (r.turnEnd) { turnEndIdx = i; break; }
  }
  expect(clause).not.toBeNull();
  expect(clauseFrameIdx).toBeLessThanOrEqual(6); // 55 hops = 440ms <= 7 * 80ms
  expect(clause.length).toBeGreaterThan(16000 * 0.5);
  expect(turnEndIdx).toBeGreaterThanOrEqual(16); // 175 hops = 1400ms (~18 * 80ms)
  expect(turnEndIdx).toBeLessThanOrEqual(19);

  let barged = false;
  for (let i = 0; i < 5; i++) {
    if (vad.pushFrame({ samples: VOICE_FRAME, isSpeaking: true, mode: 'vad', pttPressed: false }).bargeIn) {
      barged = true;
      break;
    }
  }
  expect(barged).toBe(true);
});

test('Claude Duet bilingual Say bubble renders inline waveform play button, collapsed-by-default spoken toggle, and voice-origin injected bubble', async () => {
  voiceCallController.setTestHooks({ previewMode: true, previewSpeakMs: 5000 });
  const segs = buildSegments(
    [{
      seq: 10, eventId: 'evt_duet_1', streamId: 'task:t1', taskId: 't1', attemptId: 'att1', projectId: 'orbit',
      actorKind: 'agent', actorId: 'agent:hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: 1700000000000,
      payload: {
        source: 'bus_say', phase: 'final_answer',
        text: '已经核对完配置，可以直接启动服务。',
        spoken: '設定の確認が終わりました。このまま起動して大丈夫ですよ。',
      },
    }],
    [{ inputId: 'inp_voice_1', attemptId: 'att1', body: '帮我确认一下服务配置', seq: 5, createdAt: 1700000000000, voiceMode: true }],
  );

  await act(async () => { root.render(createElement(Segments, { segs, voiceMode: true })); });
  const injected = host.querySelector('.it.u:not(.u-injected)');
  expect(injected?.getAttribute('data-voice-origin')).toBe('true');
  expect(injected?.querySelector('.voice-origin-ico')).not.toBeNull();
  expect(injected?.querySelector('[data-read-receipt="read"]')).not.toBeNull();

  expect(host.querySelector('.say-spoken-sub')).toBeNull();
  const toggleBtn = host.querySelector('button.say-spoken-toggle');
  expect(toggleBtn?.getAttribute('aria-expanded')).toBe('false');
  await act(async () => toggleBtn.click());
  expect(toggleBtn?.getAttribute('aria-expanded')).toBe('true');
  expect(host.querySelector('.say-spoken-sub')?.textContent).toBe('設定の確認が終わりました。このまま起動して大丈夫ですよ。');

  const playBtn = host.querySelector('button.say-voice-play');
  await act(async () => playBtn.click());
  expect(playBtn?.classList.contains('is-speaking')).toBe(true);
  await act(async () => playBtn.click());
  expect(playBtn?.classList.contains('is-speaking')).toBe(false);
});

test('VoiceCallController enforces active-session bus_say auto-speak, TTS fallback, <100ms barge-in, preview purity, and mic mutual exclusion', async () => {
  const h = createVoiceCallHarness();
  setVoiceSettings({ ttsModel: 'Irodori-TTS-v4.1-Small-MF-fp16', ttsVoice: 'assistant-ja', ttsSpokenLang: 'ja-JP' });

  await act(async () => {
    root.render(createElement(
      'div',
      null,
      createElement(VoiceCallBar, { scopeKey: 'call:t1' }),
      createElement(VoiceCallButton, {
        scopeKey: 'call:t1',
        taskId: 't1',
        getInitialReplies: () => [{ eventId: 'old_1', seq: 1, text: '历史消息不重播' }],
        onSubmitUtterance: () => {},
      }),
    ));
  });

  await act(async () => host.querySelector('button.voice-call-btn').click());
  expect(host.querySelector('.voice-call-bar')).not.toBeNull();
  expect(voiceCallController.getSnapshot().active).toBe(true);

  await act(async () => {
    voiceCallController.observeBusReplies('t1', [{ eventId: 'old_1', seq: 1, text: '历史消息不重播' }]);
    voiceCallController.observeBusReplies('other_task', [{ eventId: 'bg_1', seq: 20, text: '后台会话消息' }]);
    await Promise.resolve();
  });
  expect(h.synthCalls).toEqual([]);

  await act(async () => {
    voiceCallController.observeBusReplies('t1', [{ eventId: 'new_1', seq: 2, text: '中文正文', spoken: '最初の文です。次の文です。' }]);
    await Promise.resolve();
    await Promise.resolve();
  });
  expect(h.synthCalls).toEqual(['最初の文です。', '次の文です。']);
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('new_1');

  await act(async () => { feedFrames(LOUD_FRAME, 4); await Promise.resolve(); });
  expect(h.abortedPlayback).toBe(true);
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();
  h.releasePlayback();
  await act(async () => { feedFrames(QUIET_FRAME, 20); await new Promise((r) => setTimeout(r, 15)); });

  setVoiceSettings({ ttsEnabled: false, ttsEndpointUrl: undefined });
  await act(async () => {
    voiceCallController.observeBusReplies('t1', [{ eventId: 'new_2', seq: 3, text: '浏览器兜底朗读测试。' }]);
    await Promise.resolve();
    await Promise.resolve();
  });
  expect(h.browserCalls).toEqual([{ text: '浏览器兜底朗读测试。', lang: 'zh-CN' }]);

  const rec = createFakeRecognition();
  const unreg = voiceDictationController.registerTarget({
    scopeKey: 'dict:t1', getValue: () => '', setValue: () => {}, getSelection: () => ({ start: 0, end: 0 }),
    focusCursor: () => {}, recognitionFactory: () => rec,
  });
  await act(async () => { await voiceDictationController.start('dict:t1'); });
  expect(voiceCallController.getSnapshot().active).toBe(false);
  expect(voiceDictationController.getSnapshot().phase).toBe('listening');
  unreg();
});

test('VoiceCallController guards stale polish failures, mic async races, and ready-only handoff with baselineSeq preservation', async () => {
  let rejectPolish;
  const submitted = [];
  setVoiceSettings({
    provider: 'external', endpointUrl: 'http://127.0.0.1:8765',
    polishEnabled: true, polishEndpointUrl: 'http://127.0.0.1:8765', ttsEnabled: false,
  });
  createVoiceCallHarness({
    transcribeAudio: async () => ({ text: '请帮我检查最新提交记录' }),
    polishAudioText: () => new Promise((_res, rej) => { rejectPolish = rej; }),
  });

  const unreg1 = voiceCallController.registerTarget({
    scopeKey: 'call:stale-polish', taskId: 't_old', isBusy: () => true,
    onSubmitUtterance: (text) => { submitted.push(text); },
  });
  await voiceCallController.start('call:stale-polish');
  await feedUtterance(4, 20, VOICE_FRAME, 0);
  expect(typeof rejectPolish).toBe('function');

  voiceCallController.stop();
  rejectPolish(new Error('network reset'));
  await Promise.resolve();
  await Promise.resolve();
  await Promise.resolve();
  expect(submitted).toEqual([]);
  expect(voiceCallController.getSnapshot().active).toBe(false);
  expect(voiceCallController.getSnapshot().phase).toBe('idle');
  unreg1();

  let resolveDictFinish;
  const finishSpy = vi.spyOn(voiceDictationController, 'finish').mockImplementation(
    () => new Promise((resolve) => {
      resolveDictFinish = () => {
        vi.spyOn(voiceDictationController, 'getSnapshot').mockReturnValue({
          phase: 'idle', engine: null, scopeKey: null, locale: 'zh-CN', level: 0, partialText: '', notice: '',
        });
        resolve();
      };
    }),
  );
  const dictSnapSpy = vi.spyOn(voiceDictationController, 'getSnapshot').mockReturnValue({
    phase: 'listening', engine: 'webkit', scopeKey: 'dict:t2', locale: 'zh-CN', level: 0.2, partialText: '', notice: '',
  });
  const gumSpy = vi.fn(async () => ({ getTracks: () => [{ stop: vi.fn() }] }));
  voiceCallController.setTestHooks({ previewMode: false, hasMicSupport: () => true, getUserMedia: gumSpy });

  const unregUnmount = voiceCallController.registerTarget({ scopeKey: 'call:unmount-race', taskId: 't2', isBusy: () => false, onSubmitUtterance: () => {} });
  const startPromise = voiceCallController.start('call:unmount-race');
  unregUnmount();
  resolveDictFinish();
  await startPromise;
  expect(gumSpy).not.toHaveBeenCalled();
  expect(voiceCallController.getSnapshot().active).toBe(false);
  finishSpy.mockRestore();
  dictSnapSpy.mockRestore();

  let resolveResume1;
  const stop1 = vi.fn();
  const stop2 = vi.fn();
  const close1 = vi.fn();
  const close2 = vi.fn();
  let sessionCount = 0;
  createVoiceCallHarness({
    getUserMedia: async () => {
      sessionCount += 1;
      return { getTracks: () => [{ stop: sessionCount === 1 ? stop1 : stop2 }] };
    },
    createAudioContext: () => sessionCount === 1
      ? createMockAudioContext({ state: 'suspended', resume: () => new Promise((r) => { resolveResume1 = r; }), close: close1 })
      : createMockAudioContext({ close: close2 }),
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

  const spokenTexts = [];
  createVoiceCallHarness({ speakBrowser: async (text) => { spokenTexts.push(text); } });
  setVoiceSettings({ ttsEnabled: false, ttsEndpointUrl: undefined });

  const unregNew = voiceCallController.registerTarget({
    scopeKey: 'call:new-thread', taskId: null, isBusy: () => false,
    onSubmitUtterance: () => ({ taskId: 'hebi8', baselineSeq: 200 }),
  });
  await voiceCallController.start('call:new-thread');
  voiceCallController.prepareHandoff('hebi8', 200);
  unregNew();

  const unregLoading = voiceCallController.registerTarget({
    scopeKey: 'call:hebi8:loading', taskId: 'hebi8', disabled: true, isBusy: () => false, onSubmitUtterance: () => {},
  });
  expect(voiceCallController.getSnapshot().scopeKey).toBe('call:new-thread');
  unregLoading();
  expect(voiceCallController.getSnapshot().active).toBe(true);

  const unregReady = voiceCallController.registerTarget({
    scopeKey: 'call:hebi8:draft', taskId: 'hebi8', disabled: false, isBusy: () => false, onSubmitUtterance: () => {},
  });
  expect(voiceCallController.getSnapshot().scopeKey).toBe('call:hebi8:draft');
  expect(voiceCallController.getSnapshot().taskId).toBe('hebi8');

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
    scopeKey: 'call:new-thread', taskId: null, isBusy: () => false,
    onSubmitUtterance: (_text, callGen) => { capturedGen = callGen; },
  });

  await voiceCallController.start('call:new-thread');
  const gen1 = voiceCallController.getCallGen();
  expect(voiceCallController.isCallGenActive(gen1)).toBe(true);

  voiceCallController.stop();
  expect(voiceCallController.isCallGenActive(gen1)).toBe(false);

  await voiceCallController.start('call:new-thread');
  const gen2 = voiceCallController.getCallGen();
  expect(gen2).toBeGreaterThan(gen1);
  expect(voiceCallController.isCallGenActive(gen1)).toBe(false);
  expect(voiceCallController.isCallGenActive(gen2)).toBe(true);

  voiceCallController.prepareHandoff('old-chat', 0, gen1);
  expect(voiceCallController.getSnapshot().taskId).toBe(null);

  voiceCallController.prepareHandoff('fresh-chat', 12, gen2);
  expect(voiceCallController.getSnapshot().taskId).toBe('fresh-chat');
  expect(capturedGen).toBe(-1);
  unreg();
});

test('Composer blocks voice auto-submit when needsVerifyAttemptId requires human site verification', async () => {
  const followupSpy = vi.spyOn(api, 'followup').mockResolvedValue({ mode: 'queue', task: { taskId: 'verify-1' }, dispatched: true });
  voiceCallController.setTestHooks({ previewMode: true, transcribeAudio: async () => ({ text: '继续帮我跑一下测试' }) });

  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const task = {
    taskId: 'verify-1', projectId: 'orbit', title: 'Interrupted task', goal: 'Check verify gate',
    requiredCapability: 'code', preferredAdapter: 'agy', state: 'needs_verification',
    openAnnotationCount: 0, deliveryCount: 0, queuedInputCount: 0, workerCount: 0,
    version: 1, readyVersion: 1, createdAt: Date.now(), updatedAt: Date.now(),
  };

  await act(async () => {
    root.render(createElement(QueryClientProvider, { client: qc }, createElement(Composer, {
      task, members: [], editing: null, needsVerifyAttemptId: 'att-interrupted-1', onEditDone: () => {}, machines: [], projects: [],
    })));
  });

  await act(async () => host.querySelector('button.voice-call-btn').click());
  expect(voiceCallController.getSnapshot().active).toBe(true);
  await act(async () => { await feedUtterance(4, 20, VOICE_FRAME, 0); });
  expect(followupSpy).not.toHaveBeenCalled();
  followupSpy.mockRestore();
});

test('full-duplex v2 pure helpers and Segments interrupted bus_say editOf rendering', async () => {
  const longSpeech = '我已经帮你核对完音频流和队列的源码，接下来准备先补齐协议层字段和存储层接口，然后继续改造前端打断截断逻辑以及全量回归测试，顺便确认一下本地构建和端到端预览都彻底无回归。';
  const chunks = splitSpokenSentences(longSpeech);
  expect(chunks.length).toBeGreaterThanOrEqual(3);
  expect(chunks[0]).toBe('我已经帮你核对完音频流和队列的源码，');
  expect(chunks[0].length).toBeLessThanOrEqual(22);
  for (let i = 1; i < chunks.length; i++) expect(chunks[i].length).toBeLessThanOrEqual(64);

  const noPunct = '这是一段完全没有标点符号的连续中文口语播报内容需要保证首句不超过二十二个字并且后续分段都不超过六十四个字避免本地语音合成编译卡顿造成额外延迟';
  const hardChunks = splitSpokenSentences(noPunct);
  expect(hardChunks[0].length).toBeLessThanOrEqual(22);
  for (let i = 1; i < hardChunks.length; i++) expect(hardChunks[i].length).toBeLessThanOrEqual(64);
  expect(splitSpokenSentences(longSpeech, 220)).toEqual([longSpeech]);

  const monoSentences = ['第一句已经播完。', '第二句正在讲细节。', '第三句还没开始。'];
  const monoMid = computeInterruptedSayPrefix(monoSentences.join(''), undefined, monoSentences, 1, 0.5);
  expect(monoMid).toMatchObject({ wasTruncated: true, heardBody: '第一句已经播完。第二句正在…' });
  expect(monoMid.heardSpoken).toBeUndefined();
  const monoNearEnd = computeInterruptedSayPrefix(monoSentences.join(''), undefined, monoSentences, 2, 0.97);
  expect(monoNearEnd.wasTruncated).toBe(false);
  expect(monoNearEnd.heardBody).not.toMatch(/…$/);

  const biBody = '已经核对完配置。接下来直接启动服务。';
  const biSpoken = '設定の確認が終わりました。このまま起動して大丈夫ですよ。';
  const biMid = computeInterruptedSayPrefix(biBody, biSpoken, splitSpokenSentences(biSpoken), 0, 0.5);
  expect(biMid.wasTruncated).toBe(true);
  expect(biMid.heardBody.endsWith('…')).toBe(true);
  expect(biMid.heardBody.length).toBeLessThan(biBody.length);
  expect(biMid.heardSpoken?.endsWith('…')).toBe(true);
  expect(biMid.heardSpoken).toContain('設定の確認');

  const rawEvents = [
    {
      seq: 10, eventId: 'evt_say_root', streamId: 'task:t1', taskId: 't1', attemptId: 'att1', projectId: 'orbit',
      actorKind: 'agent', actorId: 'agent:hub', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: 1700000000000,
      payload: { source: 'bus_say', phase: 'final_answer', text: '完整原始播报内容。', spoken: '元の発話です。' },
    },
    {
      seq: 12, eventId: 'evt_say_rev_int', streamId: 'task:t1', taskId: 't1', attemptId: 'att1', projectId: 'orbit',
      actorKind: 'human', actorId: 'voice_interrupt', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: 1700000002000,
      payload: { source: 'bus_say', phase: 'final_answer', editOf: 'evt_say_root', interrupted: true, text: '完整原始…', spoken: '元の発…' },
    },
  ];
  const candidates = extractBusReplyCandidates(rawEvents);
  expect(candidates).toHaveLength(1);
  expect(candidates[0]).toMatchObject({ eventId: 'evt_say_root', seq: 10, text: '完整原始…', spoken: '元の発…', phase: 'final_answer', edited: true, interrupted: true });

  const segs = buildSegments(rawEvents);
  await act(async () => { root.render(createElement(Segments, { segs, voiceMode: true })); });
  const rows = host.querySelectorAll('.bus-reply-seg');
  expect(rows).toHaveLength(1);
  expect(rows[0].getAttribute('data-event-id')).toBe('evt_say_root');
  expect(rows[0].getAttribute('data-interrupted')).toBe('true');
  expect(rows[0].textContent).toContain('完整原始…');
  expect(rows[0].querySelector('.say-msg-edited')?.textContent).toBe(' · 已打断');
});

test('VoiceCallController full-duplex v2: barge-in send/stop_tts/ignore, earcons, progress preemption, and Composer inject-first', async () => {
  let transcriptQueue = [];
  const h = createVoiceCallHarness({
    thinkingPulseInitialMs: 30,
    thinkingPulseRepeatMs: 40,
    transcribeAudio: async () => ({ text: transcriptQueue.shift() ?? '' }),
  });
  setVoiceSettings();

  let baselineSeq = 10;
  const submitted = [];
  const unreg = voiceCallController.registerTarget({
    scopeKey: 'call:fd-1', taskId: 't_fd', isBusy: () => true, getBaselineSeq: () => baselineSeq,
    onSubmitUtterance: (text, _gen, viNote) => { submitted.push({ text, viNote }); },
  });
  await voiceCallController.start('call:fd-1', [], baselineSeq);

  voiceCallController.observeBusReplies('t_fd', [
    { eventId: 'prog_1', seq: 11, phase: 'commentary', text: '第一句进展正在播报。第二句进展应该被跳过。第三句进展也跳过。' },
  ]);
  await Promise.resolve();
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('prog_1');

  voiceCallController.observeBusReplies('t_fd', [
    { eventId: 'prog_1', seq: 11, phase: 'commentary', text: '第一句进展正在播报。第二句进展应该被跳过。第三句进展也跳过。' },
    { eventId: 'prog_stale', seq: 12, phase: 'commentary', text: '排队中的旧进展。' },
    { eventId: 'final_1', seq: 13, phase: 'final_answer', text: '最新结论直接播报。接下来继续说明细节。' },
  ]);
  baselineSeq = 13;
  h.releasePlayback();
  await new Promise((r) => setTimeout(r, 15));
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('final_1');
  expect(h.synthCalls).not.toContain('第三句进展也跳过。');
  expect(h.synthCalls).not.toContain('排队中的旧进展。');

  transcriptQueue = ['嗯'];
  feedFrames(LOUD_FRAME, 4);
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();
  feedFrames(QUIET_FRAME, 20);
  await new Promise((r) => setTimeout(r, 15));
  expect(h.interruptCalls).toHaveLength(0);
  expect(submitted).toHaveLength(0);
  expect(h.earcons).toEqual([]);

  voiceCallController.observeBusReplies('t_fd', [
    { eventId: 'say_stop_me', seq: 15, phase: 'final_answer', text: '这里是一段比较长的回复用来测试喊停打断截断功能。' },
  ]);
  baselineSeq = 15;
  await Promise.resolve();
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('say_stop_me');

  transcriptQueue = ['别说了'];
  await feedUtterance(4, 20, LOUD_FRAME, 15);
  expect(h.interruptCalls).toHaveLength(1);
  expect(h.interruptCalls[0].taskId).toBe('t_fd');
  expect(h.interruptCalls[0].req.eventId).toBe('say_stop_me');
  expect(h.interruptCalls[0].req.heardBody.endsWith('…')).toBe(true);
  expect(submitted).toHaveLength(0);
  expect(h.earcons).toContain('commit');

  const synthBeforeFold = h.synthCalls.length;
  voiceCallController.observeBusReplies('t_fd', [
    { eventId: 'say_stop_me', seq: 15, phase: 'final_answer', edited: true, interrupted: true, text: h.interruptCalls[0].req.heardBody },
  ]);
  await Promise.resolve();
  expect(h.synthCalls.length).toBe(synthBeforeFold);

  voiceCallController.observeBusReplies('t_fd', [
    { eventId: 'say_barge_send', seq: 20, phase: 'final_answer', text: '我先说明第一点原因，再说明第二点原因。' },
  ]);
  baselineSeq = 20;
  await Promise.resolve();
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('say_barge_send');

  h.earcons.length = 0;
  transcriptQueue = ['直接给我改代码吧'];
  await feedUtterance(4, 20, LOUD_FRAME, 50);
  expect(submitted).toHaveLength(1);
  expect(submitted[0].text).toBe('直接给我改代码吧');
  expect(submitted[0].viNote?.eventId).toBe('say_barge_send');
  expect(submitted[0].viNote?.heardBody.endsWith('…')).toBe(true);
  expect(h.earcons[0]).toBe('commit');
  expect(h.earcons).toContain('thinking_pulse');
  expect(voiceCallController.getSnapshot().phase).toBe('thinking');

  voiceCallController.observeBusReplies('t_fd', [{ eventId: 'say_after_pulse', seq: 25, phase: 'final_answer', text: '好的，马上改。' }]);
  await Promise.resolve();
  const pulseCountAtSpeak = h.earcons.filter((e) => e === 'thinking_pulse').length;
  await new Promise((r) => setTimeout(r, 60));
  expect(h.earcons.filter((e) => e === 'thinking_pulse').length).toBe(pulseCountAtSpeak);
  unreg();
  voiceCallController.stop();

  const followupSpy = vi.spyOn(api, 'followup').mockResolvedValue({ mode: 'inject', task: { taskId: 'busy-voice-1' }, dispatched: false });
  voiceCallController.resetForTests();
  voiceCallController.setTestHooks({
    previewMode: true, previewSpeakMs: 5000, getPlaybackProgress: () => 0.4,
    transcribeAudio: async () => ({ text: '插话直接跳过前面的步骤' }),
  });

  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const busyTask = {
    taskId: 'busy-voice-1', projectId: 'orbit', title: 'Busy voice task', goal: 'Test inject preference',
    requiredCapability: 'code', preferredAdapter: 'agy', state: 'running', activeAttemptId: 'att-busy-1',
    openAnnotationCount: 0, deliveryCount: 0, queuedInputCount: 0, workerCount: 0,
    version: 1, readyVersion: 1, createdAt: Date.now(), updatedAt: Date.now(),
  };

  await act(async () => {
    root.render(createElement(QueryClientProvider, { client: qc }, createElement(Composer, {
      task: busyTask, members: [], editing: null, busy: true, canInjectInTurn: true, onEditDone: () => {}, machines: [], projects: [],
    })));
  });

  await act(async () => host.querySelector('button.voice-call-btn').click());
  await act(async () => {
    voiceCallController.observeBusReplies('busy-voice-1', [{ eventId: 'evt_busy_say_1', seq: 5, phase: 'commentary', text: '正在检查很长的一段日志输出。' }]);
    await Promise.resolve();
  });
  await act(async () => { await feedUtterance(4, 20, LOUD_FRAME, 15); });
  expect(followupSpy).toHaveBeenCalledTimes(1);
  expect(followupSpy.mock.calls[0][1]).toMatchObject({
    message: '插话直接跳过前面的步骤', mode: 'inject', voiceMode: true,
    voiceInterrupt: { eventId: 'evt_busy_say_1' },
  });
  expect(followupSpy.mock.calls[0][1].voiceInterrupt.heardBody.endsWith('…')).toBe(true);
  followupSpy.mockRestore();

  const preview = createPreviewApi(Date.now());
  const boot = await preview.bootstrap();
  const targetTaskId = boot.activeTasks[0].taskId;
  const f1 = await preview.followup(targetTaskId, { message: '预览语音测试', voiceMode: true });
  const voiceSayEv = (await preview.getAttemptRaw(f1.attempt.attemptId, 0)).events.find(
    (e) => e.kind === 'acp.message_batch' && e.payload?.source === 'bus_say',
  );
  expect(voiceSayEv).toBeDefined();
  const intRes = await preview.interruptVoiceSay(targetTaskId, { eventId: voiceSayEv.eventId, heardBody: '收到，已经记下…' });
  expect(intRes).toMatchObject({ ok: true, eventId: voiceSayEv.eventId });
  expect(buildSegments((await preview.getAttemptRaw(f1.attempt.attemptId, 0)).events).find((s) => s.kind === 'busReply' && s.eventId === voiceSayEv.eventId))
    .toMatchObject({ text: '收到，已经记下…', interrupted: true, phase: 'final_answer' });

  const f2 = await preview.followup(targetTaskId, { message: '继续下一步', voiceMode: true, voiceInterrupt: { eventId: voiceSayEv.eventId, heardBody: '收到…' } });
  expect(f2.attempt).toBeDefined();
  expect(buildSegments((await preview.getAttemptRaw(f1.attempt.attemptId, 0)).events).find((s) => s.kind === 'busReply' && s.eventId === voiceSayEv.eventId))
    .toMatchObject({ text: '收到…', interrupted: true });
});

test('VoiceCallController review regressions: recording/ASR playback lock, capture-bound interrupt/mode, synthesis-pending guard, manual bilingual replay, and NewThreadPage busy PA inject/steer', async () => {
  setVoiceSettings({ ttsSpokenLang: 'ja-JP' });

  const wavSizes = [];
  const submitted = [];
  let releaseAsr = null;
  let nextAsrText = '直接继续改接口';

  const h1 = createVoiceCallHarness({
    playEarcon: () => {},
    transcribeAudio: async (blob) => {
      wavSizes.push(blob.size);
      if (releaseAsr === 'hold') {
        return await new Promise((resolve) => { releaseAsr = () => resolve({ text: nextAsrText }); });
      }
      return { text: nextAsrText };
    },
  });

  let baselineSeq = 10;
  let unreg = voiceCallController.registerTarget({
    scopeKey: 'call:r2-1', taskId: 't_r2', isBusy: () => true, getBaselineSeq: () => baselineSeq,
    onSubmitUtterance: (text, _gen, viNote) => { submitted.push({ text, viNote }); },
  });
  await voiceCallController.start('call:r2-1', [], baselineSeq);

  nextAsrText = '嗯';
  feedFrames(QUIET_FRAME, 4);
  await feedUtterance(6, 20, LOUD_FRAME, 15);
  const controlWavSize = wavSizes[0];
  expect(controlWavSize).toBeGreaterThan(0);

  voiceCallController.observeBusReplies('t_r2', [{ eventId: 'say_A', seq: 11, phase: 'final_answer', text: '这是第一条长播报内容，用来测试打断目标锁定。' }]);
  baselineSeq = 11;
  await Promise.resolve();
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('say_A');

  releaseAsr = 'hold';
  nextAsrText = '直接继续改接口';
  feedFrames(QUIET_FRAME, 4);
  feedFrames(LOUD_FRAME, 4);
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();

  const synthCountMidRec = h1.synthCalls.length;
  voiceCallController.observeBusReplies('t_r2', [{ eventId: 'say_B', seq: 12, phase: 'commentary', text: '录音期间到达的旧进展播报。' }]);
  baselineSeq = 12;
  await Promise.resolve();
  expect(h1.synthCalls.length).toBe(synthCountMidRec);

  feedFrames(LOUD_FRAME, 2);
  feedFrames(QUIET_FRAME, 20);
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().phase).toBe('transcribing');
  // Barge-in onset triggers <=32ms (earlier than idle 56ms onset), preserving >= control pre-roll + speech.
  expect(wavSizes[1]).toBeGreaterThanOrEqual(controlWavSize);
  expect(wavSizes[1] - controlWavSize).toBeLessThanOrEqual(1024);

  voiceCallController.observeBusReplies('t_r2', [{ eventId: 'say_C', seq: 13, phase: 'final_answer', text: '转写期间到达的旧总结播报。' }]);
  baselineSeq = 13;
  await Promise.resolve();
  expect(h1.synthCalls.length).toBe(synthCountMidRec);

  releaseAsr();
  await new Promise((r) => setTimeout(r, 15));
  expect(submitted).toHaveLength(1);
  expect(submitted[0].viNote?.eventId).toBe('say_A');
  expect(h1.synthCalls.length).toBe(synthCountMidRec);

  releaseAsr = 'hold';
  nextAsrText = '嗯';
  feedFrames(LOUD_FRAME, 4);
  voiceCallController.observeBusReplies('t_r2', [{ eventId: 'say_D', seq: 14, phase: 'final_answer', text: '忽略咳嗽后继续播放的回复。' }]);
  baselineSeq = 14;
  feedFrames(QUIET_FRAME, 20);
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();
  releaseAsr();
  await new Promise((r) => setTimeout(r, 15));
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('say_D');

  feedFrames(LOUD_FRAME, 4);
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();
  voiceCallController.toggleMute();
  voiceCallController.toggleMute();
  releaseAsr = null;
  nextAsrText = '这是一句全新的提问内容';
  await feedUtterance(4, 20, LOUD_FRAME, 15);
  expect(submitted).toHaveLength(2);
  expect(submitted[1].viNote).toBeUndefined();

  voiceCallController.observeBusReplies('t_r2', [{ eventId: 'say_E', seq: 15, phase: 'final_answer', text: '测试切换输入模式期间的咳嗽过滤。' }]);
  baselineSeq = 15;
  await Promise.resolve();
  await Promise.resolve();
  releaseAsr = 'hold';
  nextAsrText = '嗯';
  await feedUtterance(4, 20, LOUD_FRAME, 0);
  voiceCallController.setInputMode('ptt');
  releaseAsr();
  await new Promise((r) => setTimeout(r, 15));
  expect(submitted).toHaveLength(2);
  unreg();
  voiceCallController.stop();

  voiceCallController.resetForTests();
  const pendingSynthAborts = [];
  const playedBodies = [];
  let releasePendingSynth = null;
  let holdFirstSynth = true;
  const submitted3 = [];

  createVoiceCallHarness({
    playEarcon: () => {},
    transcribeAudio: async () => ({ text: '跳过还没出声的那句' }),
    synthesizeSpeech: (req, signal) => {
      if (holdFirstSynth) {
        holdFirstSynth = false;
        return new Promise((resolve, reject) => {
          signal.addEventListener('abort', () => {
            pendingSynthAborts.push(req.input);
            reject(new DOMException('aborted', 'AbortError'));
          }, { once: true });
          releasePendingSynth = () => resolve(new Blob([new Uint8Array([9, 9])], { type: 'audio/wav' }));
        });
      }
      playedBodies.push(req.input);
      return Promise.resolve(new Blob([new Uint8Array([1, 2, 3])], { type: 'audio/wav' }));
    },
  });

  unreg = voiceCallController.registerTarget({
    scopeKey: 'call:r2-3', taskId: 't_r2_3', isBusy: () => true,
    onSubmitUtterance: (text, _gen, viNote) => submitted3.push({ text, viNote }),
  });
  await voiceCallController.start('call:r2-3', [], 0);
  voiceCallController.setInputMode('ptt');

  voiceCallController.observeBusReplies('t_r2_3', [{ eventId: 'say_unstarted', seq: 1, phase: 'final_answer', text: '这段音频还在合成，尚未播放任何声音。' }]);
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();
  await feedPttUtterance(4, LOUD_FRAME, 15);
  expect(pendingSynthAborts).toHaveLength(1);
  expect(submitted3).toHaveLength(1);
  expect(submitted3[0].viNote).toBeUndefined();
  releasePendingSynth?.();

  holdFirstSynth = true;
  voiceCallController.observeBusReplies('t_r2_3', [{ eventId: 'prog_unstarted', seq: 2, phase: 'commentary', text: '慢速合成中的旧进展。' }]);
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();
  voiceCallController.observeBusReplies('t_r2_3', [{ eventId: 'final_fresh', seq: 3, phase: 'final_answer', text: '最新结果马上播放。' }]);
  await new Promise((r) => setTimeout(r, 15));
  expect(pendingSynthAborts).toContain('慢速合成中的旧进展。');
  expect(playedBodies).toContain('最新结果马上播放。');
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('final_fresh');
  unreg();
  voiceCallController.stop();

  voiceCallController.resetForTests();
  const submitted4 = [];
  createVoiceCallHarness({ playEarcon: () => {}, transcribeAudio: async () => ({ text: '停下来换个做法' }) });
  unreg = voiceCallController.registerTarget({
    scopeKey: 'call:r2-4', taskId: 't_bi', isBusy: () => false,
    onSubmitUtterance: (text, _gen, viNote) => submitted4.push({ text, viNote }),
  });
  await voiceCallController.start('call:r2-4', [], 10);
  voiceCallController.setInputMode('ptt');

  const biSegs = buildSegments([{
    seq: 5, eventId: 'evt_bi_replay', streamId: 'task:t_bi', taskId: 't_bi', attemptId: 'att_bi', projectId: 'orbit',
    actorKind: 'agent', actorId: 'agent:hub', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: 1700000000000,
    payload: { source: 'bus_say', phase: 'final_answer', text: '已经核对完配置，接下来准备重启服务。', spoken: '設定の確認が終わりました。これから再起動します。' },
  }]);
  await act(async () => { root.render(createElement(Segments, { segs: biSegs, voiceMode: true })); });
  await act(async () => { host.querySelector('button.say-voice-play').click(); await Promise.resolve(); await Promise.resolve(); });
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('evt_bi_replay');

  await feedPttUtterance(4, LOUD_FRAME, 15);
  expect(submitted4).toHaveLength(1);
  expect(submitted4[0].viNote?.eventId).toBe('evt_bi_replay');
  expect(submitted4[0].viNote?.heardBody).toContain('已经');
  expect(submitted4[0].viNote?.heardBody).not.toContain('設定');
  expect(submitted4[0].viNote?.heardSpoken).toContain('設定');
  unreg();
  voiceCallController.stop();

  voiceCallController.resetForTests();
  voiceCallController.setTestHooks({ previewMode: true, transcribeAudio: async () => ({ text: '语音从新建页插话到忙碌助手' }) });

  const paBoot = {
    workspaceName: 'Orbit', snapshotSeq: 10, projects: [], activeTasks: [], openInboxItems: [], setup: { currentMachineId: 'hub-node' },
    machines: [{
      machineId: 'hub-node', displayAlias: 'hub-node', status: 'online', transportMode: 'local_ws',
      agents: [{ adapter: 'agy', state: 'ready', enabled: true }, { adapter: 'codex', state: 'ready', enabled: true }],
    }],
  };
  const busyPaTimeline = {
    snapshotSeq: 42,
    task: {
      taskId: 'hebi8', projectId: '_pa', title: 'Hebi8', goal: '', requiredCapability: 'chat', preferredAdapter: 'agy',
      state: 'running', activeAttemptId: 'att_pa_1', openAnnotationCount: 0, deliveryCount: 0, queuedInputCount: 0,
      workerCount: 0, version: 1, readyVersion: 1, createdAt: Date.now(), updatedAt: Date.now(),
    },
    attempts: [{ attemptId: 'att_pa_1', machineId: 'hub-node', adapter: 'agy', state: 'running' }],
    events: [], pendingInputs: [], inTurnInputs: [], approvals: [], runtimeConfig: {},
  };

  const getMainSpy = vi.spyOn(api, 'getHebi8Main').mockResolvedValue({ task: busyPaTimeline.task });
  const getTlSpy = vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(busyPaTimeline);
  const followupPaSpy = vi.spyOn(api, 'followup').mockResolvedValue({ mode: 'inject', task: busyPaTimeline.task, dispatched: false });

  await act(async () => {
    root.render(createElement(QueryClientProvider, { client: new QueryClient({ defaultOptions: { queries: { retry: false } } }) },
      createElement(NewThreadPage, { boot: paBoot, mode: 'pa', initialMachineId: 'hub-node', initialAdapter: 'agy' })));
  });
  await act(async () => host.querySelector('button.voice-call-btn').click());
  await act(async () => { await feedUtterance(4, 20, LOUD_FRAME, 25); });
  expect(followupPaSpy).toHaveBeenCalledTimes(1);
  expect(followupPaSpy.mock.calls[0][0]).toBe('hebi8');
  expect(followupPaSpy.mock.calls[0][1]).toMatchObject({ message: '语音从新建页插话到忙碌助手', mode: 'inject', voiceMode: true });
  expect(followupPaSpy.mock.calls[0][1].machineId).toBeUndefined();
  expect(followupPaSpy.mock.calls[0][1].adapter).toBeUndefined();
  expect(followupPaSpy.mock.calls[0][1].config).toBeUndefined();
  expect(followupPaSpy.mock.calls[0][1].explicitFullPermission).toBeUndefined();

  voiceCallController.stop();
  followupPaSpy.mockClear();
  await act(async () => {
    root.render(createElement(QueryClientProvider, { client: new QueryClient({ defaultOptions: { queries: { retry: false } } }) },
      createElement(NewThreadPage, { boot: paBoot, mode: 'pa', initialMachineId: 'hub-node', initialAdapter: 'codex' })));
  });
  await act(async () => host.querySelector('button.voice-call-btn').click());
  await act(async () => { await feedUtterance(4, 20, LOUD_FRAME, 25); });
  expect(followupPaSpy).toHaveBeenCalledTimes(1);
  expect(followupPaSpy.mock.calls[0][1]).toMatchObject({ message: '语音从新建页插话到忙碌助手', mode: 'steer', voiceMode: true, adapter: 'codex' });
  getMainSpy.mockRestore();
  getTlSpy.mockRestore();
  followupPaSpy.mockRestore();

  voiceCallController.resetForTests();
  store.getState().setVoiceSettings({
    provider: 'external', endpointUrl: 'http://127.0.0.1:8765', ttsEnabled: true,
    ttsEndpointUrl: 'http://127.0.0.1:8766', ttsModel: 'tts-1', ttsVoice: 'assistant-ja', ttsSpokenLang: 'ja-JP',
  });
  const abortedChunks = [];
  const playedInputs = [];
  let releaseSecondChunk = null;
  createVoiceCallHarness({
    synthesizeSpeech: (req, sig) =>
      new Promise((resolve) => {
        sig?.addEventListener('abort', () => { abortedChunks.push(req.input); }, { once: true });
        if (req.input.includes('二番目')) {
          releaseSecondChunk = () => resolve(new Blob([new Uint8Array([1, 2, 3])], { type: 'audio/wav' }));
          return;
        }
        resolve(new Blob([new Uint8Array([1, 2, 3])], { type: 'audio/wav' }));
      }),
    playAudioBlob: async () => { playedInputs.push('chunk'); },
  });
  const unregister6 = voiceCallController.registerTarget({
    scopeKey: 'preempt-wait-scope', taskId: 'tsk_preempt_wait', isBusy: () => true, onSubmitUtterance: async () => {},
  });
  await voiceCallController.start('preempt-wait-scope', [], 10);
  voiceCallController.observeBusReplies('tsk_preempt_wait', [{
    eventId: 'evt_prog_wait_1', seq: 11, text: '正在排查两个子模块。',
    spoken: '最初の確認が終わったよ。二番目の長い合成を待っているところだよ。', phase: 'commentary',
  }]);
  await new Promise((r) => setTimeout(r, 25));
  expect(typeof releaseSecondChunk).toBe('function');
  voiceCallController.observeBusReplies('tsk_preempt_wait', [{
    eventId: 'evt_prog_wait_2', seq: 12, text: '已完成定位。', spoken: '原因が特定できたよ。', phase: 'final_answer',
  }]);
  await new Promise((r) => setTimeout(r, 30));
  expect(abortedChunks.some((s) => s.includes('二番目'))).toBe(true);
  expect(playedInputs.length).toBe(2);
  unregister6();
  voiceCallController.resetForTests();

  // 7. Route-leave auto-hangup toast, external TTS failure fallback toast, and VoiceCallBar-only high-context /compact action.
  store.setState({ toast: null });
  let speakFallbackCalls = 0;
  createVoiceCallHarness({
    synthesizeSpeech: async () => {
      throw new Error('TTS upstream 502');
    },
    speakBrowser: async () => {
      speakFallbackCalls += 1;
    },
  });
  const unreg7 = voiceCallController.registerTarget({
    scopeKey: 'call:toast-7',
    taskId: 'tsk_toast_7',
    isBusy: () => true,
    onSubmitUtterance: async () => {},
  });
  await voiceCallController.start('call:toast-7', [], 1);
  voiceCallController.observeBusReplies('tsk_toast_7', [
    { eventId: 'evt_tts_err_1', seq: 2, text: '第一句测试。第二句测试。', phase: 'final_answer' },
  ]);
  await new Promise((r) => setTimeout(r, 25));
  expect(speakFallbackCalls).toBe(2);
  expect(store.getState().toast?.tone).toBe('err');
  expect(store.getState().toast?.text).toContain('外部 TTS 合成失败');

  store.setState({ toast: null });
  unreg7();
  expect(voiceCallController.getSnapshot().active).toBe(false);
  expect(store.getState().toast?.text).toContain('实时语音已挂断');
  expect(store.getState().toast?.text).toContain('系统通知');

  voiceCallController.resetForTests();
  voiceCallController.setTestHooks({ previewMode: true });
  const compactFollowupSpy = vi.spyOn(api, 'followup').mockResolvedValue({
    mode: 'queue',
    task: { taskId: 'tsk_heavy_ctx' },
    dispatched: true,
  });
  const qc7 = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const heavyTask = {
    taskId: 'tsk_heavy_ctx',
    projectId: '_pa',
    title: 'Hebi8',
    goal: '',
    requiredCapability: 'primary-dev',
    preferredAdapter: 'agy',
    state: 'in_review',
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
        { client: qc7 },
        createElement(Composer, {
          task: heavyTask,
          members: [],
          editing: null,
          busy: false,
          contextUsage: { used: 380_000, size: 1_048_576 },
          onEditDone: () => {},
          machines: [],
          projects: [],
        }),
      ),
    );
  });
  expect(host.querySelector('.voice-bar-btn.is-compact-hint')).toBeNull();
  expect(host.querySelector('.voice-call-bar')).toBeNull();

  await act(async () => host.querySelector('button.voice-call-btn').click());
  const compactBtn = host.querySelector('button.voice-bar-btn.is-compact-hint');
  expect(compactBtn).not.toBeNull();
  expect(compactBtn.textContent).toContain('380k · 压缩加速');
  await act(async () => {
    compactBtn.click();
    await Promise.resolve();
  });
  expect(compactFollowupSpy).toHaveBeenCalledWith('tsk_heavy_ctx', {
    message: '/compact',
    mode: 'queue',
  });
  compactFollowupSpy.mockRestore();
  voiceCallController.resetForTests();
});

test('VoiceCallController stop() fires releaseStandby voice-interrupt on hangup while respecting preview purity and unbound targets', async () => {
  const h = createVoiceCallHarness();
  const unregBound = voiceCallController.registerTarget({
    scopeKey: 'call:standby-1', taskId: 'tsk_standby_1', isBusy: () => true, onSubmitUtterance: () => {},
  });
  await voiceCallController.start('call:standby-1');
  expect(voiceCallController.getSnapshot().active).toBe(true);

  voiceCallController.stop();
  expect(h.interruptCalls).toHaveLength(1);
  expect(h.interruptCalls[0]).toEqual({
    taskId: 'tsk_standby_1',
    req: { eventId: '', heardBody: '', releaseStandby: true },
  });

  // Repeated stop() on already-idle controller must not fire duplicate release requests.
  voiceCallController.stop();
  expect(h.interruptCalls).toHaveLength(1);
  unregBound();

  // Unbound target (taskId=null, e.g. standalone NewThread) does not fire releaseStandby.
  const unregUnbound = voiceCallController.registerTarget({
    scopeKey: 'call:standby-unbound', taskId: null, isBusy: () => false, onSubmitUtterance: () => {},
  });
  await voiceCallController.start('call:standby-unbound');
  voiceCallController.stop();
  expect(h.interruptCalls).toHaveLength(1);
  unregUnbound();

  // Non-preview mode without injected hook routes through api.interruptVoiceSay.
  voiceCallController.resetForTests();
  const apiSpy = vi.spyOn(api, 'interruptVoiceSay').mockResolvedValue({ ok: true, eventId: '', revisionEventId: '', seq: 0 });
  createVoiceCallHarness({ interruptVoiceSay: null });
  const unregApi = voiceCallController.registerTarget({
    scopeKey: 'call:standby-api', taskId: 'tsk_standby_api', isBusy: () => true, onSubmitUtterance: () => {},
  });
  await voiceCallController.start('call:standby-api');
  voiceCallController.stop();
  expect(apiSpy).toHaveBeenCalledTimes(1);
  expect(apiSpy).toHaveBeenCalledWith('tsk_standby_api', { eventId: '', heardBody: '', releaseStandby: true });
  unregApi();

  // Preview mode without injected hook preserves preview purity (zero API calls).
  apiSpy.mockClear();
  voiceCallController.resetForTests();
  voiceCallController.setTestHooks({ previewMode: true });
  const unregPrev = voiceCallController.registerTarget({
    scopeKey: 'call:standby-preview', taskId: 'tsk_standby_prev', isBusy: () => true, onSubmitUtterance: () => {},
  });
  await voiceCallController.start('call:standby-preview');
  voiceCallController.stop();
  expect(apiSpy).not.toHaveBeenCalled();
  unregPrev();
  apiSpy.mockRestore();
});

test('VoiceCallController keeps deferred TTS locked when a single PCM block commits Utterance 1 and starts Utterance 2', async () => {
  voiceCallController.resetForTests();
  setVoiceSettings();
  createVoiceCallHarness({
    transcribeAudio: async () => ({ text: '嗯' }),
  });

  const unreg = voiceCallController.registerTarget({
    scopeKey: 'call:same-block-handoff',
    taskId: 't_handoff',
    isBusy: () => true,
    getBaselineSeq: () => 10,
    onSubmitUtterance: () => {},
  });
  await voiceCallController.start('call:same-block-handoff', [], 10);

  // Start Utterance 1 with quiet pre-roll + loud speech
  feedFrames(QUIET_FRAME, 4);
  feedFrames(LOUD_FRAME, 4);
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();

  // Defer a bus_say reply while Utterance 1 is capturing
  voiceCallController.observeBusReplies('t_handoff', [
    { eventId: 'say_handoff', seq: 11, phase: 'final_answer', text: '等到第二段说完再播放。' },
  ]);
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();

  // Build ONE combined 16 kHz PCM block containing enough silence to commit Utterance 1 (20 * 1280 = 1600ms > 1400ms EOT)
  // followed immediately by enough voiced speech to trigger Utterance 2 (6 * 1280)
  const silenceLen = QUIET_FRAME.length * 20;
  const voiceLen = LOUD_FRAME.length * 6;
  const combined = new Float32Array(silenceLen + voiceLen);
  for (let i = 0; i < 20; i++) combined.set(QUIET_FRAME, i * QUIET_FRAME.length);
  for (let i = 0; i < 6; i++) combined.set(LOUD_FRAME, silenceLen + i * LOUD_FRAME.length);

  voiceCallController.feedTestPcmFrame(combined, 16000);
  await new Promise((r) => setTimeout(r, 15));
  // Playback MUST stay locked while Utterance 2 is still capturing
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();

  // Finish Utterance 2 -> deferred reply now plays
  feedFrames(QUIET_FRAME, 20);
  await new Promise((r) => setTimeout(r, 15));
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('say_handoff');

  voiceCallController.stop();
  unreg();
});

test('VoiceCallController does not abort TTS on silent 44.1kHz blocks after 56ms pre-TTS 48kHz sub-onset', async () => {
  voiceCallController.resetForTests();
  setVoiceSettings();
  createVoiceCallHarness();
  const unreg = voiceCallController.registerTarget({
    scopeKey: 'call:pre-tts-subonset',
    taskId: 't_subonset',
    isBusy: () => true,
    getBaselineSeq: () => 1,
    onSubmitUtterance: () => {},
  });
  await voiceCallController.start('call:pre-tts-subonset', [], 1);

  const quiet48 = new Float32Array(Math.round(48000 * 0.4));
  for (let i = 0; i < quiet48.length; i++) quiet48[i] = 0.0003 * Math.sin(i * 0.17);
  for (let off = 0; off < quiet48.length; off += 128) {
    voiceCallController.feedTestPcmFrame(quiet48.subarray(off, off + 128), 48000);
  }
  const voiced56ms = new Float32Array(Math.round(48000 * 0.056));
  for (let i = 0; i < voiced56ms.length; i++) {
    const t = i / 48000;
    voiced56ms[i] = 0.3 * (0.5 * Math.sin(2 * Math.PI * 190 * t) + 0.3 * Math.sin(2 * Math.PI * 570 * t) + 0.2 * Math.sin(2 * Math.PI * 1330 * t));
  }
  for (let off = 0; off < voiced56ms.length; off += 128) {
    voiceCallController.feedTestPcmFrame(voiced56ms.subarray(off, off + 128), 48000);
  }

  voiceCallController.observeBusReplies('t_subonset', [
    { eventId: 'say_keep', seq: 2, phase: 'final_answer', text: '这条播报在静音切换采样率时不应该被误打断。' },
  ]);
  await Promise.resolve();
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('say_keep');

  const silent44 = new Float32Array(128);
  for (let i = 0; i < 3; i++) {
    voiceCallController.feedTestPcmFrame(silent44, 44100);
  }
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('say_keep');

  voiceCallController.stop();
  unreg();
});

test('VoiceCallController fires fire-and-forget endpoint warmup on start, skips preview, ignores errors silently, and aborts on stop', async () => {
  setVoiceSettings({
    provider: 'external',
    endpointUrl: 'http://127.0.0.1:8765',
    ttsEnabled: true,
    ttsEndpointUrl: 'http://127.0.0.1:8766',
    ttsModel: 'tts-1',
    ttsVoice: 'shinku',
  });

  const signals = [];
  const ttsSpy = vi.spyOn(api, 'synthesizeSpeech').mockImplementation((_req, sig) => {
    signals.push(sig);
    return new Promise((_res, rej) => {
      sig?.addEventListener('abort', () => rej(new DOMException('aborted', 'AbortError')), { once: true });
    });
  });
  const asrSpy = vi.spyOn(api, 'transcribeAudio').mockImplementation((_blob, opts) => {
    signals.push(opts?.signal);
    return new Promise((_res, rej) => {
      opts?.signal?.addEventListener('abort', () => rej(new DOMException('aborted', 'AbortError')), { once: true });
    });
  });

  createVoiceCallHarness({ synthesizeSpeech: null, transcribeAudio: null });
  const unreg = voiceCallController.registerTarget({
    scopeKey: 'call:warmup-1', taskId: 'tsk_warm', isBusy: () => false, onSubmitUtterance: () => {},
  });
  await voiceCallController.start('call:warmup-1');
  expect(ttsSpy).toHaveBeenCalledTimes(1);
  expect(ttsSpy.mock.calls[0][0]).toMatchObject({ input: 'はい。', model: 'tts-1', voice: 'shinku' });
  expect(asrSpy).toHaveBeenCalledTimes(1);
  expect(asrSpy.mock.calls[0][0]).toBeInstanceOf(Blob);
  expect(asrSpy.mock.calls[0][0].size).toBeGreaterThan(44);
  expect(signals).toHaveLength(2);
  expect(signals.every((s) => s && !s.aborted)).toBe(true);

  voiceCallController.stop(false);
  expect(signals.every((s) => s?.aborted === true)).toBe(true);
  await Promise.resolve();
  expect(store.getState().toast).toBeNull();

  // Failing warmup endpoints must NEVER pop an error toast.
  ttsSpy.mockRejectedValueOnce(new Error('cold page 502'));
  asrSpy.mockRejectedValueOnce(new Error('asr down'));
  await voiceCallController.start('call:warmup-1');
  await new Promise((r) => setTimeout(r, 10));
  expect(store.getState().toast).toBeNull();
  voiceCallController.stop(false);

  // Preview mode skips warmup completely.
  ttsSpy.mockClear();
  asrSpy.mockClear();
  voiceCallController.setTestHooks({ previewMode: true });
  await voiceCallController.start('call:warmup-1');
  expect(ttsSpy).not.toHaveBeenCalled();
  expect(asrSpy).not.toHaveBeenCalled();
  voiceCallController.stop(false);
  unreg();
});

test('VoiceCallController 150ms prewarm, <4-char ignore standby reuse, mute releaseStandby, and idle Composer inject mode', async () => {
  let transcriptQueue = ['嗯', '帮我查一下部署状态'];
  let busyFlag = false;
  const submitted = [];
  const h = createVoiceCallHarness({
    pttPrewarmMs: 25,
    transcribeAudio: async () => ({ text: transcriptQueue.shift() ?? '' }),
  });

  const unreg = voiceCallController.registerTarget({
    scopeKey: 'call:pw-1',
    taskId: 'tsk_pw',
    isBusy: () => busyFlag,
    onSubmitUtterance: (text) => {
      submitted.push(text);
    },
  });
  await voiceCallController.start('call:pw-1');

  // Warm quiet pre-roll + short 80ms burst (< 150ms) must NOT trigger prewarm.
  feedFrames(QUIET_FRAME, 4);
  feedFrames(VOICE_FRAME, 1);
  expect(h.prewarmCalls).toEqual([]);

  // Continuing to >= 150ms active speech triggers prewarm ONCE (idempotent across extra frames).
  feedFrames(VOICE_FRAME, 2);
  expect(h.prewarmCalls).toEqual(['tsk_pw']);
  feedFrames(VOICE_FRAME, 2);
  expect(h.prewarmCalls).toEqual(['tsk_pw']);

  // Commit utterance -> ASR returns '嗯' (<4 chars ignore): MUST preserve standby (0 releaseStandby) and reuse without duplicate prewarm!
  feedFrames(QUIET_FRAME, 20);
  await new Promise((r) => setTimeout(r, 15));
  expect(submitted).toEqual([]);
  expect(h.interruptCalls).toEqual([]);

  feedFrames(VOICE_FRAME, 3);
  expect(h.prewarmCalls).toEqual(['tsk_pw']);
  feedFrames(QUIET_FRAME, 20);
  await new Promise((r) => setTimeout(r, 15));
  expect(submitted).toEqual(['帮我查一下部署状态']);

  // Muting sends releaseStandby immediately and re-arms prewarm after unmuting.
  voiceCallController.toggleMute();
  expect(h.interruptCalls).toHaveLength(1);
  expect(h.interruptCalls[0]).toEqual({
    taskId: 'tsk_pw',
    req: { eventId: '', heardBody: '', releaseStandby: true },
  });
  voiceCallController.toggleMute();

  // PTT hold >= 150ms triggers prewarm once; releasing early cancels PTT prewarm.
  voiceCallController.setInputMode('ptt');
  voiceCallController.setPttPressed(true);
  voiceCallController.setPttPressed(false);
  await new Promise((r) => setTimeout(r, 40));
  expect(h.prewarmCalls).toEqual(['tsk_pw']);

  voiceCallController.setPttPressed(true);
  await new Promise((r) => setTimeout(r, 40));
  expect(h.prewarmCalls).toEqual(['tsk_pw', 'tsk_pw']);
  voiceCallController.setPttPressed(false);

  // Busy target never triggers prewarm.
  busyFlag = true;
  voiceCallController.notifyTaskIdle('tsk_pw');
  voiceCallController.setPttPressed(true);
  await new Promise((r) => setTimeout(r, 40));
  expect(h.prewarmCalls).toEqual(['tsk_pw', 'tsk_pw']);
  voiceCallController.setPttPressed(false);
  voiceCallController.stop(false);
  unreg();

  // Idle Composer with canInjectInTurn=true sends mode='inject' so prewarmed standby is woken instead of killed.
  voiceCallController.resetForTests();
  const followupSpy = vi.spyOn(api, 'followup').mockResolvedValue({ mode: 'inject', task: { taskId: 'idle-pw-1' }, dispatched: true });
  voiceCallController.setTestHooks({ previewMode: true, transcribeAudio: async () => ({ text: '直接开始分析测试结果' }) });
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const idleTask = {
    taskId: 'idle-pw-1', projectId: 'orbit', title: 'Idle voice task', goal: 'Test idle inject',
    requiredCapability: 'code', preferredAdapter: 'agy', state: 'in_review',
    openAnnotationCount: 0, deliveryCount: 0, queuedInputCount: 0, workerCount: 0,
    version: 1, readyVersion: 1, createdAt: Date.now(), updatedAt: Date.now(),
  };
  await act(async () => {
    root.render(createElement(QueryClientProvider, { client: qc }, createElement(Composer, {
      task: idleTask, members: [], editing: null, busy: false, onEditDone: () => {}, machines: [], projects: [],
    })));
  });
  await act(async () => host.querySelector('button.voice-call-btn').click());
  await act(async () => { await feedUtterance(4, 20, VOICE_FRAME, 15); });
  expect(followupSpy).toHaveBeenCalledTimes(1);
  expect(followupSpy.mock.calls[0][1]).toMatchObject({
    message: '直接开始分析测试结果',
    mode: 'inject',
    voiceMode: true,
  });
  followupSpy.mockRestore();

  // Preview API exposes pure in-memory prewarmVoiceTask.
  const preview = createPreviewApi(Date.now());
  const boot = await preview.bootstrap();
  const pwRes = await preview.prewarmVoiceTask(boot.activeTasks[0].taskId);
  expect(pwRes).toMatchObject({ ok: true, prewarmed: false });
});

test('voice_prewarm anti-ghost rendering: empty shells stay hidden and first inTurnInput promotes to primary user bubble', async () => {
  const now = 1700000000000;
  const baseTask = {
    taskId: 'tsk_ghost', projectId: 'orbit', title: 'Voice Prewarm Timeline', goal: 'Initial goal',
    requiredCapability: 'code', preferredAdapter: 'agy', state: 'in_review',
    openAnnotationCount: 0, deliveryCount: 0, queuedInputCount: 0, workerCount: 0,
    version: 1, readyVersion: 1, createdAt: now, updatedAt: now,
  };
  const makePrewarmAttempt = (attemptId, attemptNo, state) => ({
    attemptId, taskId: 'tsk_ghost', projectId: 'orbit', attemptNo, machineId: 'hub-node', adapter: 'agy',
    triggerKind: 'voice_prewarm', voiceMode: true, initiatorActorKind: 'human', turnPresenceMode: 'human_present',
    state, startedAt: now + attemptNo * 1000, ...(state !== 'running' ? { finishedAt: now + attemptNo * 1000 + 500 } : {}),
  });

  const emptyRunning = makePrewarmAttempt('att_pw_run', 1, 'running');
  const emptyCancelled = makePrewarmAttempt('att_pw_cancel', 2, 'cancelled');
  const emptyDone = makePrewarmAttempt('att_pw_done', 3, 'succeeded');
  const activeWithInputs = makePrewarmAttempt('att_pw_used', 4, 'succeeded');

  const doneRaw = [
    { seq: 30, eventId: 'evt_tc_bus_read', streamId: 'task:tsk_ghost', taskId: 'tsk_ghost', attemptId: 'att_pw_done', projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.tool_call', visibility: 'raw_acp', createdAt: now + 3100, payload: { toolCallId: 'tc_1', name: 'bus_read', title: 'bus_read', status: 'completed' } },
    { seq: 31, eventId: 'evt_done_1', streamId: 'task:tsk_ghost', taskId: 'tsk_ghost', attemptId: 'att_pw_done', projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: now + 3200, payload: { text: 'Done.' } },
  ];
  const usedRaw = [
    { seq: 42, eventId: 'evt_say_used', streamId: 'task:tsk_ghost', taskId: 'tsk_ghost', attemptId: 'att_pw_used', projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: now + 4200, payload: { source: 'bus_say', phase: 'final_answer', text: '已经帮你查完日志了。' } },
  ];
  const tl = {
    snapshotSeq: 50, task: baseTask, attempts: [emptyRunning, emptyCancelled, emptyDone, activeWithInputs],
    deliveries: [], annotations: [], pendingInputs: [], approvals: [], sources: [], boardMembers: [], events: [],
    inTurnInputs: [
      { inputId: 'inp_first', attemptId: 'att_pw_used', body: '第一句真正说出的问题', seq: 40, createdAt: now + 4000, voiceMode: true },
      { inputId: 'inp_second', attemptId: 'att_pw_used', body: '第二句中途补充', seq: 45, createdAt: now + 4500, voiceMode: true },
    ],
    recentAttemptRaw: { att_pw_run: [], att_pw_cancel: [], att_pw_done: doneRaw, att_pw_used: usedRaw },
    attemptRawComplete: { att_pw_run: false, att_pw_cancel: true, att_pw_done: true, att_pw_used: true },
  };
  expect(isEmptyVoicePrewarmAttempt(emptyRunning, tl, [])).toBe(true);
  expect(isEmptyVoicePrewarmAttempt(emptyCancelled, tl, [])).toBe(true);
  expect(isEmptyVoicePrewarmAttempt(emptyDone, tl, doneRaw)).toBe(true);
  expect(isEmptyVoicePrewarmAttempt(activeWithInputs, tl, usedRaw)).toBe(false);

  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  for (const [id, raw] of [['att_pw_run', []], ['att_pw_cancel', []], ['att_pw_done', doneRaw], ['att_pw_used', usedRaw]]) {
    qc.setQueryData(['attempt-raw', id], raw);
  }
  await act(async () => {
    root.render(createElement(QueryClientProvider, { client: qc }, createElement(SessionConversation, { taskId: 'tsk_ghost', tl, displayOnly: true })));
  });

  // Only the non-empty voice_prewarm turn renders; all 3 empty shells are completely hidden.
  const turns = host.querySelectorAll('.turn');
  expect(turns).toHaveLength(1);
  expect(turns[0].getAttribute('data-attempt-id')).toBe('att_pw_used');
  expect(host.textContent).not.toContain('追问');
  expect(host.textContent).not.toContain('语音预热');
  expect(host.textContent).not.toContain('Done.');
  expect(host.textContent).not.toContain('已停止');

  const userBubbles = turns[0].querySelectorAll('.it.u');
  expect(userBubbles).toHaveLength(2);
  expect(userBubbles[0].classList.contains('u-injected')).toBe(false);
  expect(userBubbles[0].getAttribute('data-input-id')).toBe('inp_first');
  expect(userBubbles[0].getAttribute('data-voice-origin')).toBe('true');
  expect(userBubbles[0].textContent).toContain('第一句真正说出的问题');
  expect(userBubbles[0].textContent).not.toContain('已并入');
  expect(userBubbles[1].classList.contains('u-injected')).toBe(false);
  expect(userBubbles[1].getAttribute('data-input-id')).toBe('inp_second');
  expect(userBubbles[1].textContent).toContain('第二句中途补充');
  expect(userBubbles[1].textContent).not.toContain('已并入');
  expect(userBubbles[1].querySelector('[data-read-receipt="read"]')).not.toBeNull();
  expect(turns[0].textContent).toContain('已经帮你查完日志了。');

  // Direct Turn fallback also hides an empty voice_prewarm shell.
  await act(async () => {
    root.render(createElement(QueryClientProvider, { client: qc }, createElement(Turn, { attempt: emptyDone, index: 0, isLast: true, tl, displayOnly: true, rawEnabled: false })));
  });
  expect(host.querySelector('.turn')).toBeNull();

  // Cold-cache >6-turn timeline: historical voice_prewarm attempts without preloaded raw hydrate via invisible loaders,
  // never starve historical raw slots, reveal real bus_say after settlement, and keep confirmed empty shells hidden.
  expect(isEmptyVoicePrewarmAttempt(emptyDone, tl, undefined, false)).toBe(false);
  const longAttempts = [
    makePrewarmAttempt('att_cold_vp_say', 1, 'succeeded'),
    makePrewarmAttempt('att_cold_vp_empty', 2, 'succeeded'),
    { ...makePrewarmAttempt('att_cold_hist_3', 3, 'succeeded'), triggerKind: 'followup', promptText: '历史常规问题' },
    ...Array.from({ length: 6 }, (_, idx) => ({ ...makePrewarmAttempt(`att_recent_${idx + 4}`, idx + 4, 'succeeded'), triggerKind: 'followup', promptText: `近期问题 ${idx + 4}` })),
  ];
  const coldTl = {
    ...tl, attempts: longAttempts, inTurnInputs: [],
    recentAttemptRaw: Object.fromEntries(longAttempts.slice(-6).map((a) => [a.attemptId, []])),
    attemptRawComplete: Object.fromEntries(longAttempts.slice(-6).map((a) => [a.attemptId, true])),
  };
  const rawDeferred = new Map();
  const rawSpy = vi.spyOn(api, 'getAttemptRaw').mockImplementation((aid) => {
    if (aid === 'att_cold_vp_say' || aid === 'att_cold_vp_empty' || aid === 'att_cold_hist_3') {
      return new Promise((resolve) => { rawDeferred.set(aid, resolve); });
    }
    return Promise.resolve({ events: [], nextCursor: 0, hasMore: false });
  });
  const coldQc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  await act(async () => {
    root.render(createElement(QueryClientProvider, { client: coldQc }, createElement(SessionConversation, { taskId: 'tsk_ghost', tl: coldTl, displayOnly: true })));
    await new Promise((r) => setTimeout(r, 15));
  });
  expect(host.querySelector('[data-attempt-id="att_cold_vp_say"]')).toBeNull();
  expect(host.querySelector('[data-attempt-id="att_cold_vp_empty"]')).toBeNull();
  expect(rawDeferred.has('att_cold_vp_empty') || rawDeferred.has('att_cold_hist_3')).toBe(true);
  await act(async () => {
    rawDeferred.get('att_cold_hist_3')?.({ events: [{ seq: 300, eventId: 'ev_h3', streamId: 'task:tsk_ghost', taskId: 'tsk_ghost', attemptId: 'att_cold_hist_3', projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: now + 3000, payload: { source: 'bus_say', phase: 'final_answer', text: '历史第三轮回答' } }], nextCursor: 300, hasMore: false });
    rawDeferred.get('att_cold_vp_empty')?.({ events: [{ seq: 200, eventId: 'ev_vpe', streamId: 'task:tsk_ghost', taskId: 'tsk_ghost', attemptId: 'att_cold_vp_empty', projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: now + 2000, payload: { text: 'Done.' } }], nextCursor: 200, hasMore: false });
    await new Promise((r) => setTimeout(r, 25));
  });
  expect(rawDeferred.has('att_cold_vp_say')).toBe(true);
  await act(async () => {
    rawDeferred.get('att_cold_vp_say')?.({ events: [{ seq: 100, eventId: 'ev_vps', streamId: 'task:tsk_ghost', taskId: 'tsk_ghost', attemptId: 'att_cold_vp_say', projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: now + 1000, payload: { source: 'bus_say', phase: 'final_answer', text: '冷缓存历史预热真实回复' } }], nextCursor: 100, hasMore: false });
    await new Promise((r) => setTimeout(r, 25));
  });
  expect(host.querySelector('[data-attempt-id="att_cold_vp_say"]')?.textContent).toContain('冷缓存历史预热真实回复');
  expect(host.querySelector('[data-attempt-id="att_cold_vp_empty"]')).toBeNull();
  expect(host.querySelector('[data-attempt-id="att_cold_hist_3"]')?.textContent).toContain('历史第三轮回答');
  rawSpy.mockRestore();
});

test('in-flight prewarm serializes releaseStandby on hangup/mute and never injures unmuted redial', async () => {
  voiceCallController.resetForTests();
  const resolvers = [];
  const h = createVoiceCallHarness({
    prewarmVoiceTask: () => new Promise((resolve) => { resolvers.push(() => resolve({ ok: true, prewarmed: true, attemptId: 'att_pw_race' })); }),
    transcribeAudio: async () => ({ text: '测试' }),
  });
  const unreg = voiceCallController.registerTarget({ scopeKey: 'call:pw-race', taskId: 'tsk_pw_race', isBusy: () => false, onSubmitUtterance: async () => {} });

  // 1. Hangup while prewarm is in-flight waits for prewarm before releasing standby.
  await voiceCallController.start('call:pw-race', [], 0);
  feedFrames(QUIET_FRAME, 2);
  feedFrames(VOICE_FRAME, 3);
  expect(resolvers).toHaveLength(1);
  voiceCallController.stop(true);
  expect(h.interruptCalls).toHaveLength(0);
  resolvers[0]();
  await new Promise((r) => setTimeout(r, 15));
  expect(h.interruptCalls).toHaveLength(1);
  expect(h.interruptCalls[0]).toMatchObject({ taskId: 'tsk_pw_race', req: { releaseStandby: true } });

  // 2. Mute while in-flight defers release until settle (staying muted sends once; unmuting before settle suppresses stale release).
  await voiceCallController.start('call:pw-race', [], 0);
  feedFrames(QUIET_FRAME, 2);
  feedFrames(VOICE_FRAME, 3);
  expect(resolvers).toHaveLength(2);
  voiceCallController.toggleMute();
  expect(h.interruptCalls).toHaveLength(1);
  resolvers[1]();
  await new Promise((r) => setTimeout(r, 15));
  expect(h.interruptCalls).toHaveLength(2);
  voiceCallController.toggleMute(); // unmute
  feedFrames(VOICE_FRAME, 3);
  expect(resolvers).toHaveLength(3);
  voiceCallController.toggleMute();
  voiceCallController.toggleMute(); // unmute before settle
  resolvers[2]();
  await new Promise((r) => setTimeout(r, 15));
  expect(h.interruptCalls).toHaveLength(2);

  // 3. Hangup + immediate redial on same task while old prewarm is still in-flight never cancels the new call.
  voiceCallController.notifyTaskIdle('tsk_pw_race');
  feedFrames(VOICE_FRAME, 3);
  expect(resolvers).toHaveLength(4);
  voiceCallController.stop(true);
  await voiceCallController.start('call:pw-race', [], 0);
  resolvers[3]();
  await new Promise((r) => setTimeout(r, 15));
  expect(h.interruptCalls).toHaveLength(2);

  voiceCallController.stop(false);
  unreg();
});

