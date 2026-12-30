// @vitest-environment happy-dom
import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { Composer } from '../src/session/Composer';
import { NewThreadPage } from '../src/pages/NewThreadPage';
import { VoiceCallBar, VoiceCallButton, extractBusReplyCandidates } from '../src/session/VoiceCallControls';
import {
  VoiceVadEngine,
  joinVoiceClauses,
  meetsSpeculativePrefixThreshold,
  pickBackchannelPhrase,
  voiceCallController,
} from '../src/lib/voiceCall';
import { voiceDictationController } from '../src/lib/voiceDictation';
import { api } from '../src/lib/api';
import { createPreviewApi } from '../src/preview/api';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';
import {
  CLAUSE_QUIET_FRAMES,
  EOT_QUIET_FRAMES,
  LOUD_FRAME,
  QUIET_FRAME,
  VOICE_FRAME,
  createVoiceCallHarness,
  feedFrames,
  feedUtterance,
  setVoiceSettings,
} from './support/voiceCallHarness.mjs';

let host, root;
globalThis.IS_REACT_ACT_ENVIRONMENT = true;

beforeEach(() => {
  localStorage.clear();
  voiceDictationController.resetForTests();
  voiceCallController.resetForTests();
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  store.setState({ toast: null, orbitLocale: 'zh-CN', voiceSettings: null });
});

afterEach(async () => {
  voiceDictationController.resetForTests();
  voiceCallController.resetForTests();
  await act(async () => root.unmount());
  host.remove();
  vi.restoreAllMocks();
});

test('speculative pure helpers enforce balanced >=12 CJK / >=5 word threshold, smart clause join, and locale-matched backchannels', () => {
  expect(meetsSpeculativePrefixThreshold('帮我查一下今天日志')).toBe(false); // 9 CJK chars
  expect(meetsSpeculativePrefixThreshold('帮我查一下今天的语音日志')).toBe(true); // 12 CJK chars
  expect(meetsSpeculativePrefixThreshold('check the build logs')).toBe(false); // 4 words
  expect(meetsSpeculativePrefixThreshold('check the build logs now')).toBe(true); // 5 words
  expect(joinVoiceClauses(['帮我查一下', '今天的日志'])).toBe('帮我查一下今天的日志');
  expect(joinVoiceClauses(['check the', 'build logs'])).toBe('check the build logs');

  expect(pickBackchannelPhrase('en-US', 'zh-CN', 0)).toEqual({ text: 'Got it, one second.', lang: 'en-US' });
  expect(pickBackchannelPhrase('en-US', 'zh-CN', 1)).toEqual({ text: 'Right, let me check.', lang: 'en-US' });
  expect(pickBackchannelPhrase('ja-JP', 'zh-CN', 0)).toEqual({ text: 'はい、少し整理しますね。', lang: 'ja-JP' });
  expect(pickBackchannelPhrase('', 'zh-CN', 0)).toEqual({ text: '收到，我理一下。', lang: 'zh-CN' });
  expect(pickBackchannelPhrase('', 'zh-CN', 1)).toEqual({ text: '明白，我看一下。', lang: 'zh-CN' });

  // Two-tier VAD emits 440ms clause before 1400ms EOT and drops pure trailing silence after Clause 2.
  const vad = new VoiceVadEngine();
  for (let i = 0; i < 4; i++) vad.pushFrame({ samples: QUIET_FRAME, isSpeaking: false, mode: 'vad', pttPressed: false });
  for (let i = 0; i < 4; i++) vad.pushFrame({ samples: VOICE_FRAME, isSpeaking: false, mode: 'vad', pttPressed: false });
  let firstClause = null;
  for (let i = 0; i < CLAUSE_QUIET_FRAMES; i++) {
    const out = vad.pushFrame({ samples: QUIET_FRAME, isSpeaking: false, mode: 'vad', pttPressed: false });
    if (out.clause) firstClause = out.clause;
    expect(out.turnEnd).toBe(false);
    expect(out.speechActive).toBe(true);
  }
  expect(firstClause).not.toBeNull();
  for (let i = 0; i < 4; i++) vad.pushFrame({ samples: VOICE_FRAME, isSpeaking: false, mode: 'vad', pttPressed: false });
  let secondClause = null;
  let sawTurnEnd = false;
  let residualAtTurnEnd = null;
  for (let i = 0; i < EOT_QUIET_FRAMES; i++) {
    const out = vad.pushFrame({ samples: QUIET_FRAME, isSpeaking: false, mode: 'vad', pttPressed: false });
    if (out.clause) secondClause = out.clause;
    if (out.turnEnd) {
      sawTurnEnd = true;
      residualAtTurnEnd = out.utterance;
      break;
    }
  }
  expect(secondClause).not.toBeNull();
  expect(sawTurnEnd).toBe(true);
  expect(residualAtTurnEnd).toBeNull();
});

test('<=32ms hop-by-hop barge-in aborts in-flight TTS synthesis before audio start and keeps deferredReplies floor-locked across 440ms..1399ms pauses', async () => {
  setVoiceSettings();
  const abortedInputs = [];
  let releasePendingSynth = null;
  let holdNextSynth = true;
  let transcriptQueue = ['嗯'];
  const submitted = [];

  const h = createVoiceCallHarness({
    transcribeAudio: async () => ({ text: transcriptQueue.shift() ?? '' }),
    synthesizeSpeech: (req, signal) => {
      if (holdNextSynth) {
        holdNextSynth = false;
        return new Promise((resolve, reject) => {
          signal.addEventListener('abort', () => {
            abortedInputs.push(req.input);
            reject(new DOMException('aborted', 'AbortError'));
          }, { once: true });
          releasePendingSynth = () => resolve(new Blob([new Uint8Array([1, 2, 3])], { type: 'audio/wav' }));
        });
      }
      return Promise.resolve(new Blob([new Uint8Array([1, 2, 3])], { type: 'audio/wav' }));
    },
  });

  const unreg = voiceCallController.registerTarget({
    scopeKey: 'call:barge-floor',
    taskId: 'tsk_bf',
    isBusy: () => true,
    getBaselineSeq: () => 20,
    onSubmitUtterance: (text, _gen, viNote, vsNote) => {
      submitted.push({ text, viNote, vsNote });
    },
  });
  await voiceCallController.start('call:barge-floor', [], 20);

  // Warm quiet baseline so VAD floor is seeded cleanly.
  feedFrames(QUIET_FRAME, 4);

  // 1. Trigger external TTS synthesis (in-flight HTTP fetch -> speakingEventId is STILL null, hasActivePlayback() is true).
  voiceCallController.observeBusReplies('tsk_bf', [
    { eventId: 'say_inflight', seq: 21, phase: 'final_answer', text: '正在合成中的回复尚未出声。' },
  ]);
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();

  // Feed 8ms (128-sample) hops one by one and prove abort fires within <= 32ms (< 35ms)!
  let abortedAtMs = -1;
  for (let hop = 0; hop < 10; hop++) {
    voiceCallController.feedTestPcmFrame(LOUD_FRAME.subarray(hop * 128, (hop + 1) * 128), 16000);
    if (abortedInputs.length > 0 && abortedAtMs < 0) {
      abortedAtMs = (hop + 1) * 8;
      break;
    }
  }
  expect(abortedInputs).toEqual(['正在合成中的回复尚未出声。']);
  expect(abortedAtMs).toBeGreaterThan(0);
  expect(abortedAtMs).toBeLessThanOrEqual(32);
  releasePendingSynth?.();

  // Also verify VOICE_FRAME (0.25 amp) triggers <=32ms hop-by-hop on standalone VoiceVadEngine.
  const hopVad = new VoiceVadEngine();
  for (let i = 0; i < 4; i++) hopVad.pushFrame({ samples: QUIET_FRAME, isSpeaking: false, mode: 'vad', pttPressed: false });
  let voiceBargeMs = -1;
  for (let hop = 0; hop < 10; hop++) {
    const out = hopVad.pushFrame({
      samples: VOICE_FRAME.subarray(hop * 128, (hop + 1) * 128),
      isSpeaking: true,
      mode: 'vad',
      pttPressed: false,
    });
    if (out.bargeIn) {
      voiceBargeMs = (hop + 1) * 8;
      break;
    }
  }
  expect(voiceBargeMs).toBeGreaterThan(0);
  expect(voiceBargeMs).toBeLessThanOrEqual(32);

  // 2. Continue speech, then pause 440ms..1399ms mid-sentence while a late reply arrives -> MUST stay floor-locked!
  feedFrames(LOUD_FRAME, 2);
  feedFrames(QUIET_FRAME, CLAUSE_QUIET_FRAMES);
  await new Promise((r) => setTimeout(r, 15));
  voiceCallController.observeBusReplies('tsk_bf', [
    { eventId: 'say_deferred_midpause', seq: 22, phase: 'final_answer', text: '停顿期间到达的回复不应漏出。' },
  ]);
  await Promise.resolve();
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();
  expect(h.synthCalls).toEqual([]);

  // Continue silence past 1400ms EOT -> full utterance resolves to 'ignore' ('嗯') -> deferred reply now releases cleanly.
  feedFrames(QUIET_FRAME, 14);
  await new Promise((r) => setTimeout(r, 15));
  expect(submitted).toEqual([]);
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('say_deferred_midpause');
  h.releasePlayback();

  // 3. When a mid-sentence pause leads into a valid 'send' utterance, deferred replies are cleared instead of leaking.
  transcriptQueue = ['帮我看一下', '这个接口'];
  feedFrames(LOUD_FRAME, 4);
  feedFrames(QUIET_FRAME, CLAUSE_QUIET_FRAMES);
  await new Promise((r) => setTimeout(r, 15));
  voiceCallController.observeBusReplies('tsk_bf', [
    { eventId: 'say_should_drop', seq: 23, phase: 'final_answer', text: '新提问生效前到达的旧回复应被清空。' },
  ]);
  feedFrames(LOUD_FRAME, 4);
  feedFrames(QUIET_FRAME, EOT_QUIET_FRAMES);
  await new Promise((r) => setTimeout(r, 20));
  expect(submitted).toHaveLength(1);
  expect(submitted[0].text).toBe('帮我看一下这个接口');
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();

  voiceCallController.stop(false);
  unreg();
});

test('440ms streaming clause ASR renders live caption in VoiceCallBar, triggers balanced speculative prefix, commits tail, and skips prefix on unbound targets', async () => {
  setVoiceSettings();
  let clausesToReturn = ['帮我检查一下今天的构建日志状态', '顺便只看后端'];
  const submitted = [];
  createVoiceCallHarness({
    transcribeAudio: async () => ({ text: clausesToReturn.shift() ?? '' }),
  });

  await act(async () => {
    root.render(createElement(
      'div',
      null,
      createElement(VoiceCallBar, { scopeKey: 'call:spec-ui' }),
      createElement(VoiceCallButton, {
        scopeKey: 'call:spec-ui',
        taskId: 'tsk_spec_1',
        busy: true,
        onSubmitUtterance: (text, _gen, _vi, voiceStream) => {
          submitted.push({ text, voiceStream });
        },
      }),
    ));
  });

  await act(async () => host.querySelector('button.voice-call-btn').click());
  expect(host.querySelector('[data-testid="voice-call-live-caption"]')).toBeNull();

  await act(async () => {
    feedFrames(QUIET_FRAME, 4);
    feedFrames(VOICE_FRAME, 4);
    feedFrames(QUIET_FRAME, CLAUSE_QUIET_FRAMES);
    await new Promise((r) => setTimeout(r, 15));
  });
  const cap1 = host.querySelector('[data-testid="voice-call-live-caption"]');
  expect(cap1?.textContent).toBe('帮我检查一下今天的构建日志状态');
  expect(submitted).toHaveLength(1);
  expect(submitted[0].text).toBe('帮我检查一下今天的构建日志状态');
  expect(submitted[0].voiceStream?.stage).toBe('prefix');
  const uttId = submitted[0].voiceStream?.utteranceId;
  expect(typeof uttId).toBe('string');

  await act(async () => {
    feedFrames(VOICE_FRAME, 4);
    feedFrames(QUIET_FRAME, CLAUSE_QUIET_FRAMES);
    await new Promise((r) => setTimeout(r, 15));
  });
  expect(host.querySelector('[data-testid="voice-call-live-caption"]')?.textContent)
    .toBe('帮我检查一下今天的构建日志状态顺便只看后端');

  await act(async () => {
    feedFrames(QUIET_FRAME, 14);
    await new Promise((r) => setTimeout(r, 15));
  });
  expect(host.querySelector('[data-testid="voice-call-live-caption"]')).toBeNull();
  expect(submitted).toHaveLength(2);
  expect(submitted[1]).toEqual({
    text: '顺便只看后端',
    voiceStream: {
      utteranceId: uttId,
      stage: 'commit',
      fullText: '帮我检查一下今天的构建日志状态顺便只看后端',
    },
  });
  expect(voiceCallController.getSnapshot().phase).toBe('thinking');

  // Unbound target (taskId === null) skips early prefix and submits once at EOT.
  voiceCallController.stop(false);
  const unboundSubmitted = [];
  clausesToReturn = ['please check all failing unit tests', 'in the backend'];
  const unregUnbound = voiceCallController.registerTarget({
    scopeKey: 'call:unbound-spec',
    taskId: null,
    isBusy: () => false,
    onSubmitUtterance: (text, _gen, _vi, voiceStream) => {
      unboundSubmitted.push({ text, voiceStream });
    },
  });
  await voiceCallController.start('call:unbound-spec');
  feedFrames(QUIET_FRAME, 4);
  feedFrames(VOICE_FRAME, 4);
  feedFrames(QUIET_FRAME, CLAUSE_QUIET_FRAMES);
  await new Promise((r) => setTimeout(r, 15));
  expect(voiceCallController.getSnapshot().liveTranscript).toBe('please check all failing unit tests');
  expect(unboundSubmitted).toEqual([]);

  feedFrames(VOICE_FRAME, 4);
  feedFrames(QUIET_FRAME, EOT_QUIET_FRAMES);
  await new Promise((r) => setTimeout(r, 15));
  expect(unboundSubmitted).toEqual([{ text: 'please check all failing unit tests in the backend', voiceStream: undefined }]);
  voiceCallController.stop(false);
  unregUnbound();

  // Preview API accepts empty stage='commit' cleanly without creating an empty turn.
  const preview = createPreviewApi(Date.now());
  const boot = await preview.bootstrap();
  const pTid = boot.activeTasks[0].taskId;
  const beforeLen = (await preview.getTaskTimeline(pTid)).attempts.length;
  const commitRes = await preview.followup(pTid, {
    message: '',
    mode: 'inject',
    voiceMode: true,
    voiceStream: { utteranceId: 'utt_prev_1', stage: 'commit', fullText: '测试前缀' },
  });
  expect(commitRes.dispatched).toBe(false);
  expect((await preview.getTaskTimeline(pTid)).attempts.length).toBe(beforeLen);
});

test('tail ASR failure cancels speculative gate without empty commit; prefix/commit enforce strict ordering and failure fallback via Composer; mute during transcribing unlocks playback', async () => {
  setVoiceSettings();

  // 1. Tail ASR failure after prefix MUST cancel gate (NOT send empty commit!) and prompt retry.
  let callNum = 0;
  const submitted1 = [];
  const h1 = createVoiceCallHarness({
    transcribeAudio: async () => {
      callNum += 1;
      if (callNum === 1) return { text: '帮我检查一下今天的语音延迟状态' };
      throw new Error('ASR 502 upstream timeout');
    },
  });
  const unreg1 = voiceCallController.registerTarget({
    scopeKey: 'call:tail-fail',
    taskId: 'tsk_tail_fail',
    isBusy: () => true,
    onSubmitUtterance: async (text, _gen, _vi, voiceStream) => {
      submitted1.push({ text, voiceStream });
    },
  });
  await voiceCallController.start('call:tail-fail', [], 1);
  feedFrames(QUIET_FRAME, 4);
  feedFrames(VOICE_FRAME, 4);
  feedFrames(QUIET_FRAME, CLAUSE_QUIET_FRAMES);
  await new Promise((r) => setTimeout(r, 15));
  expect(submitted1).toHaveLength(1);
  expect(submitted1[0].voiceStream?.stage).toBe('prefix');

  // Clause 2 ASR throws -> EOT MUST cancel gate via releaseStandby and NEVER emit stage:'commit'!
  feedFrames(VOICE_FRAME, 4);
  feedFrames(QUIET_FRAME, EOT_QUIET_FRAMES);
  await new Promise((r) => setTimeout(r, 20));
  expect(submitted1).toHaveLength(1); // Zero empty commit sent!
  expect(h1.interruptCalls).toEqual([
    { taskId: 'tsk_tail_fail', req: { eventId: '', heardBody: '', releaseStandby: true } },
  ]);
  expect(store.getState().toast?.tone).toBe('err');
  expect(voiceCallController.getSnapshot().phase).toBe('listening');
  voiceCallController.stop(false);
  unreg1();

  // 2. Prefix/commit strict causal ordering AND prefix-failure full fallback via real Composer (mutateAsync).
  voiceCallController.resetForTests();
  store.setState({ toast: null });
  let releaseDelayedPrefix = null;
  let modeForTest = 'delay_then_ok';
  const followupSpy = vi.spyOn(api, 'followup').mockImplementation((_id, req) => {
    if (req.voiceStream?.stage === 'prefix') {
      if (modeForTest === 'delay_then_ok') {
        return new Promise((resolve) => {
          releaseDelayedPrefix = () =>
            resolve({
              mode: 'inject',
              task: { taskId: 'tsk_comp_ord' },
              pendingInput: {
                inputId: 'inp_ord_prefix',
                taskId: 'tsk_comp_ord',
                projectId: 'orbit',
                kind: 'followup',
                source: 'human',
                body: req.message,
                payload: { mode: 'inject', voiceMode: true },
                state: 'queued',
                position: 1,
                createdAt: Date.now(),
                updatedAt: Date.now(),
              },
              dispatched: false,
            });
        });
      }
      if (modeForTest === 'fail_prefix') {
        return Promise.reject(new Error('prefix network flap'));
      }
    }
    return Promise.resolve({ mode: req.mode ?? 'inject', task: { taskId: 'tsk_comp_ord' }, dispatched: false });
  });
  let clausesQueue = ['请帮我核对一下接口超时重试配置', '请帮我核对一下接口超时重试配置', '顺便看下错误码'];
  voiceCallController.setTestHooks({
    previewMode: true,
    transcribeAudio: async () => ({ text: clausesQueue.shift() ?? '' }),
  });
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const compTask = {
    taskId: 'tsk_comp_ord', projectId: 'orbit', title: 'Order Composer', goal: 'Test',
    requiredCapability: 'code', preferredAdapter: 'agy', state: 'running', activeAttemptId: 'att_1',
    openAnnotationCount: 0, deliveryCount: 0, queuedInputCount: 0, workerCount: 0,
    version: 1, readyVersion: 1, createdAt: Date.now(), updatedAt: Date.now(),
  };
  qc.setQueryData(['task-timeline', compTask.taskId], {
    task: compTask, attempts: [], deliveries: [], annotations: [], pendingInputs: [], approvals: [], sources: [], boardMembers: [], events: [],
  });
  await act(async () => {
    root.render(createElement(QueryClientProvider, { client: qc }, createElement(Composer, {
      task: compTask, editing: null, busy: true, onEditDone: () => {}, machines: [], projects: [],
    })));
  });
  await act(async () => host.querySelector('button.voice-call-btn').click());

  // 2a. Slow prefix: EOT arrives BEFORE prefix resolves -> commit MUST wait until prefix settles!
  await act(async () => {
    feedFrames(QUIET_FRAME, 4);
    feedFrames(VOICE_FRAME, 4);
    feedFrames(QUIET_FRAME, CLAUSE_QUIET_FRAMES);
    await new Promise((r) => setTimeout(r, 15));
    feedFrames(QUIET_FRAME, 14);
    await new Promise((r) => setTimeout(r, 20));
  });
  expect(followupSpy).toHaveBeenCalledTimes(1);
  expect(followupSpy.mock.calls[0][1].voiceStream?.stage).toBe('prefix');

  await act(async () => {
    releaseDelayedPrefix?.();
    await new Promise((r) => setTimeout(r, 20));
  });
  expect(followupSpy).toHaveBeenCalledTimes(2);
  expect(followupSpy.mock.calls[1][1]).toMatchObject({
    message: '',
    voiceMode: true,
    voiceStream: { stage: 'commit', fullText: '请帮我核对一下接口超时重试配置' },
  });
  expect(store.getState().toast).toBeNull();
  expect(qc.getQueryData(['task-timeline', compTask.taskId]).pendingInputs.map((p) => p.inputId)).toEqual(['inp_ord_prefix']);

  // 2b. Failed prefix -> EOT falls back to normal full-text submission without voiceStream!
  followupSpy.mockClear();
  modeForTest = 'fail_prefix';
  await act(async () => {
    feedFrames(VOICE_FRAME, 4);
    feedFrames(QUIET_FRAME, CLAUSE_QUIET_FRAMES);
    await new Promise((r) => setTimeout(r, 15));
    feedFrames(VOICE_FRAME, 4);
    feedFrames(QUIET_FRAME, EOT_QUIET_FRAMES);
    await new Promise((r) => setTimeout(r, 25));
  });
  expect(followupSpy).toHaveBeenCalledTimes(2);
  expect(followupSpy.mock.calls[0][1].voiceStream?.stage).toBe('prefix');
  expect(followupSpy.mock.calls[1][1]).toMatchObject({
    message: '请帮我核对一下接口超时重试配置顺便看下错误码',
    voiceMode: true,
  });
  expect(followupSpy.mock.calls[1][1].voiceStream).toBeUndefined();
  followupSpy.mockRestore();

  // 3. Muting during phase:'transcribing' MUST reset phase and unlock deferred & subsequent replies!
  voiceCallController.resetForTests();
  setVoiceSettings();
  let releaseStuckAsr = null;
  const hMute = createVoiceCallHarness({
    transcribeAudio: () => new Promise((resolve) => { releaseStuckAsr = () => resolve({ text: '静音前正在识别' }); }),
  });
  const unregMute = voiceCallController.registerTarget({
    scopeKey: 'call:mute-unlock',
    taskId: 'tsk_mute_unlock',
    isBusy: () => true,
    getBaselineSeq: () => 5,
    onSubmitUtterance: () => {},
  });
  await voiceCallController.start('call:mute-unlock', [], 5);
  feedFrames(QUIET_FRAME, 4);
  feedFrames(VOICE_FRAME, 4);
  feedFrames(QUIET_FRAME, EOT_QUIET_FRAMES);
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().phase).toBe('transcribing');

  // Deferred reply arrives while transcribing, then user mutes -> phase exits transcribing & deferred reply flushes!
  voiceCallController.observeBusReplies('tsk_mute_unlock', [
    { eventId: 'say_after_mute', seq: 6, phase: 'final_answer', text: '静音解除转写锁后正常播报。' },
  ]);
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();

  voiceCallController.toggleMute();
  await Promise.resolve();
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().phase).not.toBe('transcribing');
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('say_after_mute');
  hMute.releasePlayback();
  await Promise.resolve();

  // Old ASR resolves late + user unmutes -> subsequent replies continue playing cleanly (zero permanent lock!).
  releaseStuckAsr?.();
  await new Promise((r) => setTimeout(r, 15));
  voiceCallController.toggleMute(); // unmute
  voiceCallController.observeBusReplies('tsk_mute_unlock', [
    { eventId: 'say_after_unmute', seq: 7, phase: 'final_answer', text: '取消静音后的新回复也正常播报。' },
  ]);
  await Promise.resolve();
  await Promise.resolve();
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('say_after_unmute');
  hMute.releasePlayback();
  voiceCallController.stop(false);
  unregMute();
});

test('1000ms post-commit ephemeral spoken backchannel fires on slow thinking, cancels on early bus_say, preempts on real bus_say, and never calls /voice-interrupt', async () => {
  setVoiceSettings({ ttsSpokenLang: 'zh-CN' });
  let transcriptQueue = ['帮我查日志', '继续看报错', '再查一次内存'];
  const h = createVoiceCallHarness({
    backchannelDelayMs: 35,
    transcribeAudio: async () => ({ text: transcriptQueue.shift() ?? '' }),
  });

  const unreg = voiceCallController.registerTarget({
    scopeKey: 'call:bc-1',
    taskId: 'tsk_bc',
    isBusy: () => true,
    getBaselineSeq: () => 10,
    onSubmitUtterance: () => {},
  });
  await voiceCallController.start('call:bc-1', [], 10);

  feedFrames(QUIET_FRAME, 4);
  await feedUtterance(4, EOT_QUIET_FRAMES, VOICE_FRAME, 15);
  expect(voiceCallController.getSnapshot().phase).toBe('thinking');
  expect(h.synthCalls).toEqual([]);

  await new Promise((r) => setTimeout(r, 55));
  expect(h.synthCalls).toEqual(['收到，我理一下。']);
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();
  expect(voiceCallController.getSnapshot().phase).toBe('thinking');

  voiceCallController.observeBusReplies('tsk_bc', [
    { eventId: 'real_say_1', seq: 11, phase: 'final_answer', text: '日志结果已经出来了。' },
  ]);
  await new Promise((r) => setTimeout(r, 20));
  expect(h.abortedPlayback).toBe(true);
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('real_say_1');
  h.releasePlayback();
  await Promise.resolve();

  const synthCountBefore2 = h.synthCalls.length;
  await feedUtterance(4, EOT_QUIET_FRAMES, VOICE_FRAME, 10);
  voiceCallController.observeBusReplies('tsk_bc', [
    { eventId: 'real_say_2', seq: 12, phase: 'final_answer', text: '快速结论已就绪。' },
  ]);
  await new Promise((r) => setTimeout(r, 55));
  expect(h.synthCalls.slice(synthCountBefore2)).toEqual(['快速结论已就绪。']);
  h.releasePlayback();
  await Promise.resolve();

  await feedUtterance(4, EOT_QUIET_FRAMES, VOICE_FRAME, 15);
  await new Promise((r) => setTimeout(r, 55));
  expect(h.synthCalls.at(-1)).toBe('明白，我看一下。');
  expect(voiceCallController.getSnapshot().speakingEventId).toBeNull();

  transcriptQueue = ['别说了'];
  await feedUtterance(4, EOT_QUIET_FRAMES, LOUD_FRAME, 15);
  expect(h.interruptCalls).toEqual([]);

  voiceCallController.stop(false);
  unreg();
});

test('earlier clause ASR failure suppresses speculative prefix and partial EOT submission cleanly', async () => {
  setVoiceSettings();
  let callNum = 0;
  const submitted = [];
  createVoiceCallHarness({
    transcribeAudio: async () => {
      callNum += 1;
      if (callNum === 1) throw new Error('ASR clause 1 timeout');
      return { text: '第二段超过十二个汉字的语音内容在这里' };
    },
  });

  const unreg = voiceCallController.registerTarget({
    scopeKey: 'call:early-asr-fail',
    taskId: 'tsk_early_fail',
    isBusy: () => true,
    onSubmitUtterance: (text, _gen, _vi, voiceStream) => {
      submitted.push({ text, voiceStream });
    },
  });
  await voiceCallController.start('call:early-asr-fail', [], 1);
  feedFrames(QUIET_FRAME, 4);

  // Clause 1 fails ASR -> Clause 2 succeeds with >= 12 CJK chars -> neither prefix nor partial EOT may submit!
  feedFrames(VOICE_FRAME, 4);
  feedFrames(QUIET_FRAME, CLAUSE_QUIET_FRAMES);
  await new Promise((r) => setTimeout(r, 15));

  feedFrames(VOICE_FRAME, 4);
  feedFrames(QUIET_FRAME, CLAUSE_QUIET_FRAMES);
  await new Promise((r) => setTimeout(r, 15));
  expect(submitted).toEqual([]);

  feedFrames(QUIET_FRAME, 14);
  await new Promise((r) => setTimeout(r, 20));
  expect(submitted).toEqual([]);
  expect(store.getState().toast?.tone).toBe('err');
  expect(voiceCallController.getSnapshot().phase).toBe('listening');

  voiceCallController.stop(false);
  unreg();
});

test('rawAudioMode toggle in VoiceCallBar persists preference, releases idle voice-prewarm, skips speculative prefix, and uploads merged 16kHz WAV with ASR transcript via Composer', async () => {
  setVoiceSettings();
  const uploaded = [];
  const prewarmCalls = [];
  const interruptCalls = [];
  const followupSpy = vi.spyOn(api, 'followup').mockResolvedValue({
    mode: 'queue',
    task: { taskId: 'tsk_raw_audio' },
    dispatched: true,
  });

  let clauses = ['Please check my pronunciation of thorough', 'and schedule in this sentence'];
  const uploadedAtt = {
    sha256: 'a'.repeat(64),
    name: 'voice-utterance.wav',
    mimeType: 'audio/wav',
    sizeBytes: 4096,
  };
  voiceCallController.setTestHooks({
    previewMode: true,
    transcribeAudio: async () => ({ text: clauses.shift() ?? '' }),
    prewarmVoiceTask: async (taskId) => {
      prewarmCalls.push(taskId);
      return { taskId, prewarmed: true };
    },
    interruptVoiceSay: async (taskId, req) => {
      interruptCalls.push({ taskId, req });
    },
    uploadVoiceAudio: async (wavBlob, filename) => {
      uploaded.push({ blob: wavBlob, filename, bytes: new Uint8Array(await wavBlob.arrayBuffer()) });
      return uploadedAtt;
    },
  });

  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const idleTask = {
    taskId: 'tsk_raw_audio',
    projectId: 'orbit',
    title: 'Raw Audio Voice Session',
    goal: 'Practice English pronunciation',
    requiredCapability: 'code',
    preferredAdapter: 'agy',
    state: 'in_review',
    activeAttemptId: null,
    openAnnotationCount: 0,
    deliveryCount: 0,
    queuedInputCount: 0,
    workerCount: 0,
    version: 1,
    readyVersion: 1,
    createdAt: Date.now(),
    updatedAt: Date.now(),
  };
  qc.setQueryData(['task-timeline', idleTask.taskId], {
    task: idleTask,
    attempts: [],
    deliveries: [],
    annotations: [],
    pendingInputs: [],
    approvals: [],
    sources: [],
    boardMembers: [],
    events: [],
  });

  await act(async () => {
    root.render(
      createElement(
        QueryClientProvider,
        { client: qc },
        createElement(Composer, {
          task: idleTask,
          editing: null,
          onEditDone: () => {},
          machines: [],
          projects: [],
        }),
      ),
    );
  });

  await act(async () => host.querySelector('button.voice-call-btn').click());
  const rawBtn = host.querySelector('[data-testid="voice-bar-raw-audio"]');
  expect(rawBtn).not.toBeNull();
  expect(rawBtn.textContent).toBe('原声');
  expect(rawBtn.getAttribute('aria-pressed')).toBe('false');
  expect(rawBtn.classList.contains('is-active')).toBe(false);

  // Toggling rawAudioMode ON while idle persists to localStorage and releases idle text-only voice-prewarm.
  await act(async () => rawBtn.click());
  expect(rawBtn.getAttribute('aria-pressed')).toBe('true');
  expect(rawBtn.classList.contains('is-active')).toBe(true);
  expect(localStorage.getItem('orbit.voiceCall.rawAudio')).toBe('1');
  expect(interruptCalls).toEqual([
    { taskId: 'tsk_raw_audio', req: { eventId: '', heardBody: '', releaseStandby: true } },
  ]);

  // Speak two clauses (>= 5 Latin words in Clause 1, 440ms pause, Clause 2, 1400ms EOT):
  // - live caption updates at 440ms
  // - prewarmVoiceTask is skipped
  // - stage:'prefix' is skipped
  // - single merged 16kHz WAV is uploaded at 1400ms EOT and submitted via queue + attachments
  await act(async () => {
    feedFrames(QUIET_FRAME, 4);
    feedFrames(VOICE_FRAME, 4);
    feedFrames(QUIET_FRAME, CLAUSE_QUIET_FRAMES);
    await new Promise((r) => setTimeout(r, 15));
  });
  expect(prewarmCalls).toEqual([]);
  expect(followupSpy).toHaveBeenCalledTimes(0);
  expect(host.querySelector('[data-testid="voice-call-live-caption"]')?.textContent).toBe(
    'Please check my pronunciation of thorough',
  );

  await act(async () => {
    feedFrames(VOICE_FRAME, 4);
    feedFrames(QUIET_FRAME, EOT_QUIET_FRAMES);
    await new Promise((r) => setTimeout(r, 25));
  });

  expect(prewarmCalls).toEqual([]);
  expect(uploaded).toHaveLength(1);
  expect(uploaded[0].filename).toBe('voice-utterance.wav');
  expect(uploaded[0].blob.type).toBe('audio/wav');
  // Verify RIFF/WAVE header and merged multi-clause PCM length (> single 4-frame clause).
  expect(String.fromCharCode(...uploaded[0].bytes.slice(0, 4))).toBe('RIFF');
  expect(String.fromCharCode(...uploaded[0].bytes.slice(8, 12))).toBe('WAVE');
  expect(uploaded[0].bytes.length).toBeGreaterThan(44 + VOICE_FRAME.length * 6 * 2);

  expect(followupSpy).toHaveBeenCalledTimes(1);
  expect(followupSpy.mock.calls[0][0]).toBe('tsk_raw_audio');
  expect(followupSpy.mock.calls[0][1]).toMatchObject({
    message: 'Please check my pronunciation of thorough and schedule in this sentence',
    mode: 'queue',
    voiceMode: true,
    attachments: [uploadedAtt],
  });
  expect(followupSpy.mock.calls[0][1].voiceStream).toBeUndefined();

  // Toggling rawAudioMode OFF clears localStorage persistence.
  await act(async () => rawBtn.click());
  expect(rawBtn.getAttribute('aria-pressed')).toBe('false');
  expect(localStorage.getItem('orbit.voiceCall.rawAudio')).toBeNull();

  followupSpy.mockRestore();
});

test('sequential bus_say(items) replies queue without self-preemption and edit_of preserves omitted spoken on conversational bubbles', async () => {
  setVoiceSettings();
  const playedSentences = [];
  const abortedInputs = [];
  let pendingPlayResolve = null;
  let holdFirstSynth = true;
  let releaseFirstSynth = null;

  createVoiceCallHarness({
    synthesizeSpeech: (req, signal) => {
      playedSentences.push(req.input);
      if (holdFirstSynth && req.input.includes('第一条第一句')) {
        holdFirstSynth = false;
        return new Promise((resolve, reject) => {
          const onAbort = () => {
            abortedInputs.push(req.input);
            reject(new DOMException('aborted', 'AbortError'));
          };
          signal?.addEventListener('abort', onAbort, { once: true });
          releaseFirstSynth = () => {
            signal?.removeEventListener('abort', onAbort);
            resolve(new Blob([new Uint8Array([1, 2])], { type: 'audio/wav' }));
          };
        });
      }
      return Promise.resolve(new Blob([new Uint8Array([1, 2])], { type: 'audio/wav' }));
    },
    playAudioBlob: (_blob, signal) =>
      new Promise((resolve) => {
        const done = () => {
          signal?.removeEventListener('abort', done);
          resolve();
        };
        signal?.addEventListener('abort', done, { once: true });
        pendingPlayResolve = done;
      }),
  });

  const unreg = voiceCallController.registerTarget({
    scopeKey: 'call:items-seq',
    taskId: 'tsk_items_seq',
    isBusy: () => true,
    getBaselineSeq: () => 10,
    onSubmitUtterance: () => {},
  });
  await voiceCallController.start('call:items-seq', [], 10);

  // Paced bus_say(items=[item0, item1, item2], end=true): items 0..1 omit phase (undefined), item 2 has final_answer.
  voiceCallController.observeBusReplies('tsk_items_seq', [
    { eventId: 'it_0', seq: 11, text: '第一条第一句。第一条第二句。' },
  ]);
  await Promise.resolve();
  // Item 1 arrives while item 0 sentence 0 is still synthesizing (before audioStarted) -> MUST NOT abort item 0!
  voiceCallController.observeBusReplies('tsk_items_seq', [
    { eventId: 'it_0', seq: 11, text: '第一条第一句。第一条第二句。' },
    { eventId: 'it_1', seq: 12, text: '第二条接着说。' },
  ]);
  expect(abortedInputs).toEqual([]);
  releaseFirstSynth?.();
  await new Promise((r) => setTimeout(r, 15));
  expect(voiceCallController.getSnapshot().speakingEventId).toBe('it_0');

  // Item 2 arrives while item 0 is still speaking sentence 0 and item 1 is queued -> item 1 MUST stay queued!
  voiceCallController.observeBusReplies('tsk_items_seq', [
    { eventId: 'it_0', seq: 11, text: '第一条第一句。第一条第二句。' },
    { eventId: 'it_1', seq: 12, text: '第二条接着说。' },
    { eventId: 'it_2', seq: 13, phase: 'final_answer', text: '第三条最终收尾。' },
  ]);

  // Drain all 4 sentences sequentially.
  for (let step = 0; step < 4; step++) {
    const fn = pendingPlayResolve;
    pendingPlayResolve = null;
    fn?.();
    await new Promise((r) => setTimeout(r, 15));
  }
  expect(abortedInputs).toEqual([]);
  expect(playedSentences).toEqual([
    '第一条第一句。',
    '第一条第二句。',
    '第二条接着说。',
    '第三条最终收尾。',
  ]);
  voiceCallController.stop(false);
  unreg();

  // extractBusReplyCandidates: editOf preserves omitted spoken on conversational edits,
  // updates spoken when explicitly provided, and clears omitted spoken when promoted to Detail.
  const mkEv = (seq, eventId, payload) => ({
    seq, eventId, streamId: 'att_1', projectId: 'orbit', taskId: 'tsk_edit_spoken', attemptId: 'att_1',
    actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp',
    payload: { source: 'bus_say', ...payload }, createdAt: 1700000000000 + seq * 1000,
  });
  const rootEv = mkEv(1, 'e_root', { text: '初版文字。', spoken: '元の発話です。' });
  const editKeepSpoken = mkEv(2, 'e_rev1', { editOf: 'e_root', text: '修正后文字。' });
  expect(extractBusReplyCandidates([rootEv, editKeepSpoken])).toEqual([
    expect.objectContaining({ eventId: 'e_root', text: '修正后文字。', spoken: '元の発話です。', edited: true }),
  ]);

  const editNewSpoken = mkEv(3, 'e_rev2', { editOf: 'e_root', text: '再次修正。', spoken: '新しい発話です。' });
  expect(extractBusReplyCandidates([rootEv, editKeepSpoken, editNewSpoken])).toEqual([
    expect.objectContaining({ eventId: 'e_root', text: '再次修正。', spoken: '新しい発話です。', edited: true }),
  ]);

  const editToDetailNoSpoken = mkEv(4, 'e_rev3', { editOf: 'e_root', text: '| A | B |\n| --- | --- |\n| 1 | 2 |' });
  expect(extractBusReplyCandidates([rootEv, editToDetailNoSpoken])).toEqual([]);

  const editToDetailWithSpoken = mkEv(5, 'e_rev4', {
    editOf: 'e_root',
    text: '| A | B |\n| --- | --- |\n| 1 | 2 |',
    spoken: '表を更新しました。',
  });
  expect(extractBusReplyCandidates([rootEv, editToDetailWithSpoken])).toEqual([
    expect.objectContaining({ eventId: 'e_root', text: '', spoken: '表を更新しました。', edited: true }),
  ]);
});

test('NewThreadPage forwards rawAudioMode WAV attachments across chat/project/PA and voiceCall forces standby release on busy rawAudio toggle & in-flight prewarm', async () => {
  setVoiceSettings();
  const uploadedAtt = {
    sha256: 'b'.repeat(64),
    name: 'voice-utterance.wav',
    mimeType: 'audio/wav',
    sizeBytes: 2048,
  };
  const ntBoot = {
    workspaceName: 'Orbit',
    snapshotSeq: 20,
    projects: [{
      projectId: 'proj_1',
      displayName: 'Alpha',
      defaultBranch: 'master',
      defaultCapability: 'primary-dev',
      defaultAdapter: 'agy',
      anchors: { 'primary-dev': { machine: 'hub-node', path: '/home/orbit/alpha' } },
      parts: [{ partId: 'part_1', name: 'Alpha', kind: 'git', locations: [{ locationId: 'loc_1', machineId: 'hub-node', path: '/home/orbit/alpha', isDefault: true }] }],
      activeTaskCount: 0,
      blockedTaskCount: 0,
      archived: false,
      updatedAt: 1000,
    }],
    activeTasks: [],
    openInboxItems: [],
    setup: { currentMachineId: 'hub-node' },
    machines: [{
      machineId: 'hub-node',
      displayAlias: 'hub-node',
      status: 'online',
      transportMode: 'local_ws',
      agents: [
        { adapter: 'agy', state: 'ready', enabled: true },
        { adapter: 'codex', state: 'ready', enabled: true },
      ],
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

  const createTaskSpy = vi.spyOn(api, 'createTask').mockImplementation(async (projectId) => ({
    task: { taskId: `tsk_${projectId}` },
    dispatched: true,
  }));
  const getMainSpy = vi.spyOn(api, 'getHebi8Main').mockResolvedValue({ task: busyPaTimeline.task });
  const getTlSpy = vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(busyPaTimeline);
  const followupSpy = vi.spyOn(api, 'followup').mockResolvedValue({ mode: 'queue', task: busyPaTimeline.task, dispatched: false });

  voiceCallController.setTestHooks({
    previewMode: true,
    transcribeAudio: async () => ({ text: 'Please check my intonation here' }),
    uploadVoiceAudio: async () => uploadedAtt,
  });

  // 1. chat mode createTask receives raw-audio WAV attachment.
  await act(async () => {
    root.render(createElement(QueryClientProvider, { client: new QueryClient({ defaultOptions: { queries: { retry: false } } }) },
      createElement(NewThreadPage, { key: 'nt-chat', boot: ntBoot, mode: 'chat', initialMachineId: 'hub-node', initialAdapter: 'agy' })));
  });
  await act(async () => host.querySelector('button.voice-call-btn').click());
  voiceCallController.setRawAudioMode(true);
  await act(async () => { await feedUtterance(4, EOT_QUIET_FRAMES, VOICE_FRAME, 25); });
  expect(createTaskSpy).toHaveBeenCalledTimes(1);
  expect(createTaskSpy.mock.calls[0][0]).toBe('_scratch');
  expect(createTaskSpy.mock.calls[0][1]).toMatchObject({
    goal: 'Please check my intonation here',
    voiceMode: true,
    attachments: [uploadedAtt],
  });
  voiceCallController.stop(false);

  // 2. project mode createTask receives raw-audio WAV attachment.
  createTaskSpy.mockClear();
  await act(async () => {
    root.render(createElement(QueryClientProvider, { client: new QueryClient({ defaultOptions: { queries: { retry: false } } }) },
      createElement(NewThreadPage, { key: 'nt-proj', boot: ntBoot, mode: 'project', initialProjectId: 'proj_1', initialMachineId: 'hub-node', initialAdapter: 'agy' })));
  });
  await act(async () => host.querySelector('button.voice-call-btn').click());
  await act(async () => { await feedUtterance(4, EOT_QUIET_FRAMES, VOICE_FRAME, 25); });
  expect(createTaskSpy).toHaveBeenCalledTimes(1);
  expect(createTaskSpy.mock.calls[0][0]).toBe('proj_1');
  expect(createTaskSpy.mock.calls[0][1]).toMatchObject({
    goal: 'Please check my intonation here',
    voiceMode: true,
    attachments: [uploadedAtt],
  });
  voiceCallController.stop(false);

  // 3. busy PA mode (unchanged runtime) disables inject and sends mode:'queue' + attachments (never drops WAV on inject!).
  await act(async () => {
    root.render(createElement(QueryClientProvider, { client: new QueryClient({ defaultOptions: { queries: { retry: false } } }) },
      createElement(NewThreadPage, { key: 'nt-pa-agy', boot: ntBoot, mode: 'pa', initialMachineId: 'hub-node', initialAdapter: 'agy' })));
  });
  await act(async () => host.querySelector('button.voice-call-btn').click());
  await act(async () => { await feedUtterance(4, EOT_QUIET_FRAMES, VOICE_FRAME, 25); });
  expect(followupSpy).toHaveBeenCalledTimes(1);
  expect(followupSpy.mock.calls[0][0]).toBe('hebi8');
  expect(followupSpy.mock.calls[0][1]).toMatchObject({
    message: 'Please check my intonation here',
    mode: 'queue',
    voiceMode: true,
    attachments: [uploadedAtt],
  });
  voiceCallController.stop(false);

  // 4. busy PA mode (changed adapter) sends mode:'steer' + attachments.
  followupSpy.mockClear();
  await act(async () => {
    root.render(createElement(QueryClientProvider, { client: new QueryClient({ defaultOptions: { queries: { retry: false } } }) },
      createElement(NewThreadPage, { key: 'nt-pa-codex', boot: ntBoot, mode: 'pa', initialMachineId: 'hub-node', initialAdapter: 'codex' })));
  });
  await act(async () => host.querySelector('button.voice-call-btn').click());
  await act(async () => { await feedUtterance(4, EOT_QUIET_FRAMES, VOICE_FRAME, 25); });
  expect(followupSpy).toHaveBeenCalledTimes(1);
  expect(followupSpy.mock.calls[0][1]).toMatchObject({
    message: 'Please check my intonation here',
    mode: 'steer',
    voiceMode: true,
    adapter: 'codex',
    attachments: [uploadedAtt],
  });

  createTaskSpy.mockRestore();
  getMainSpy.mockRestore();
  getTlSpy.mockRestore();
  followupSpy.mockRestore();

  // 5. Standby release gaps:
  // 5a. setRawAudioMode(true) MUST release standby even when target.isBusy() === true (e.g. open prewarm / 45s bus_read standby).
  voiceCallController.resetForTests();
  const hBusy = createVoiceCallHarness();
  const unregBusy = voiceCallController.registerTarget({
    scopeKey: 'call:raw-busy',
    taskId: 'tsk_raw_busy',
    isBusy: () => true,
    onSubmitUtterance: () => {},
  });
  await voiceCallController.start('call:raw-busy', [], 1);
  voiceCallController.setRawAudioMode(true);
  expect(hBusy.interruptCalls).toEqual([
    { taskId: 'tsk_raw_busy', req: { eventId: '', heardBody: '', releaseStandby: true } },
  ]);
  voiceCallController.stop(false);
  unregBusy();

  // 5b. Explicit setInputMode('ptt') after prefix while inflightPrewarm is still pending forces releaseStandby once prewarm settles!
  voiceCallController.resetForTests();
  let resolvePrewarm = null;
  let asrCall = 0;
  const hForce = createVoiceCallHarness({
    prewarmVoiceTask: () => new Promise((resolve) => {
      resolvePrewarm = () => resolve({ ok: true, prewarmed: true });
    }),
    transcribeAudio: async () => {
      asrCall += 1;
      return { text: '帮我检查一下今天的语音延迟配置情况' };
    },
  });
  const unregForce = voiceCallController.registerTarget({
    scopeKey: 'call:force-rel',
    taskId: 'tsk_force_rel',
    isBusy: () => false,
    onSubmitUtterance: async () => {},
  });
  await voiceCallController.start('call:force-rel', [], 1);
  feedFrames(QUIET_FRAME, 4);
  feedFrames(VOICE_FRAME, 4); // >= 150ms triggers inflightPrewarm
  expect(typeof resolvePrewarm).toBe('function');
  feedFrames(QUIET_FRAME, CLAUSE_QUIET_FRAMES); // 440ms clause triggers speculative prefix
  await new Promise((r) => setTimeout(r, 15));

  // Switch input mode while call is still active, !muted, !rawAudioMode, and prewarm is STILL in-flight.
  voiceCallController.setInputMode('ptt');
  expect(hForce.interruptCalls).toEqual([]);
  resolvePrewarm?.();
  await new Promise((r) => setTimeout(r, 15));
  expect(hForce.interruptCalls).toEqual([
    { taskId: 'tsk_force_rel', req: { eventId: '', heardBody: '', releaseStandby: true } },
  ]);
  voiceCallController.stop(false);
  unregForce();

  // 5c. Tail ASR failure (cancelSpeculativeGate) while inflightPrewarm is still pending forces releaseStandby!
  voiceCallController.resetForTests();
  let resolvePrewarm2 = null;
  let asrCall2 = 0;
  const hForceTail = createVoiceCallHarness({
    prewarmVoiceTask: () => new Promise((resolve) => {
      resolvePrewarm2 = () => resolve({ ok: true, prewarmed: true });
    }),
    transcribeAudio: async () => {
      asrCall2 += 1;
      if (asrCall2 === 1) return { text: '帮我检查一下今天的语音延迟配置情况' };
      throw new Error('tail ASR timeout');
    },
  });
  const unregForceTail = voiceCallController.registerTarget({
    scopeKey: 'call:force-tail',
    taskId: 'tsk_force_tail',
    isBusy: () => false,
    onSubmitUtterance: async () => {},
  });
  await voiceCallController.start('call:force-tail', [], 1);
  feedFrames(QUIET_FRAME, 4);
  feedFrames(VOICE_FRAME, 4);
  expect(typeof resolvePrewarm2).toBe('function');
  feedFrames(QUIET_FRAME, CLAUSE_QUIET_FRAMES);
  await new Promise((r) => setTimeout(r, 15));
  feedFrames(VOICE_FRAME, 4);
  feedFrames(QUIET_FRAME, EOT_QUIET_FRAMES);
  await new Promise((r) => setTimeout(r, 20));
  expect(hForceTail.interruptCalls).toEqual([]);
  resolvePrewarm2?.();
  await new Promise((r) => setTimeout(r, 15));
  expect(hForceTail.interruptCalls).toEqual([
    { taskId: 'tsk_force_tail', req: { eventId: '', heardBody: '', releaseStandby: true } },
  ]);
  voiceCallController.stop(false);
  unregForceTail();
});
