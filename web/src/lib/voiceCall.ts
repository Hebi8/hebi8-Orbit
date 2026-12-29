import type {
  AudioPolishResponse,
  AudioSpeechRequest,
  AudioTranscribeResponse,
  VoiceInterruptNote,
  VoiceInterruptRequest,
  VoiceInterruptResponse,
  VoicePrewarmResponse,
  VoiceProviderMode,
} from '../generated/protocol';
import { isPreview } from '../preview/mode';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { api } from './api';
import { hasAudioRecorderSupport, startPcmCaptureStream, type PcmCaptureHandle } from './audioRecorder';
import { buildDictationContext, localeToIso639, type DictationContextInput } from './dictationContext';
import { voiceDictationController } from './voiceDictation';
import { encodeWav16kMonoBlob } from './voiceDsp';
import { VoiceEarconController, type VoiceEarconKind } from './voice/earcons';
import {
  canUseExternalTts,
  classifyVoiceUtterance,
  computeInterruptedSayPrefix,
  detectSpeechLang,
  shouldRunVoicePolish,
  splitSpokenSentences,
  stripSpeakableMarkdown,
  type InterruptedSayPrefix,
  type VoiceCallInputMode,
  type VoiceUtteranceClassification,
} from './voice/speechText';
import { VoiceTtsPlayback, type CapturedUtteranceInterrupt } from './voice/ttsPlayback';
import {
  MIN_UTTERANCE_SAMPLES,
  PREWARM_SPEECH_MS,
  PREWARM_SPEECH_SAMPLES,
  TARGET_SAMPLE_RATE,
  VoiceVadEngine,
  type VoiceVadFrameInput,
  type VoiceVadFrameOutput,
} from './voice/vadEngine';

export {
  canUseExternalTts,
  classifyVoiceUtterance,
  computeInterruptedSayPrefix,
  detectSpeechLang,
  splitSpokenSentences,
  stripSpeakableMarkdown,
  VoiceVadEngine,
};
export type {
  InterruptedSayPrefix,
  VoiceCallInputMode,
  VoiceUtteranceClassification,
  VoiceVadFrameInput,
  VoiceVadFrameOutput,
};

export type VoiceCallPhase =
  | 'idle'
  | 'starting'
  | 'listening'
  | 'transcribing'
  | 'thinking'
  | 'speaking';

export interface VoiceCallSnapshot {
  active: boolean;
  phase: VoiceCallPhase;
  taskId: string | null;
  scopeKey: string | null;
  inputMode: VoiceCallInputMode;
  pttPressed: boolean;
  muted: boolean;
  level: number;
  speakingEventId: string | null;
}

export type VoiceCallSubmitResult =
  | string
  | { taskId: string; baselineSeq?: number }
  | void;

export interface VoiceCallTargetBinding {
  scopeKey: string;
  taskId: string | null;
  inDrawer?: boolean;
  disabled?: boolean;
  isBusy: () => boolean;
  getBaselineSeq?: () => number;
  getContextInput?: () => DictationContextInput;
  onVoiceInterrupted?: () => void;
  onSubmitUtterance: (
    text: string,
    callGen: number,
    voiceInterrupt?: VoiceInterruptNote,
  ) => Promise<VoiceCallSubmitResult> | VoiceCallSubmitResult;
}

export interface VoiceReplyCandidate {
  eventId: string;
  seq: number;
  text: string;
  spoken?: string;
  phase?: 'commentary' | 'final_answer';
  edited?: boolean;
  interrupted?: boolean;
  late?: boolean;
}

export interface VoiceCallTestHooks {
  previewMode?: boolean | null;
  previewSpeakMs?: number;
  thinkingPulseInitialMs?: number;
  thinkingPulseRepeatMs?: number;
  pttPrewarmMs?: number;
  hasMicSupport?: (() => boolean) | null;
  getUserMedia?: ((constraints: MediaStreamConstraints) => Promise<MediaStream>) | null;
  createAudioContext?: (() => AudioContext) | null;
  transcribeAudio?: ((blob: Blob, opts: { language?: string; prompt?: string; provider?: VoiceProviderMode; signal?: AbortSignal }) => Promise<AudioTranscribeResponse>) | null;
  polishAudioText?: ((req: { text: string; context?: string }) => Promise<AudioPolishResponse>) | null;
  synthesizeSpeech?: ((req: AudioSpeechRequest, signal?: AbortSignal) => Promise<Blob>) | null;
  playAudioBlob?: ((blob: Blob, signal: AbortSignal) => Promise<void>) | null;
  speakBrowser?: ((text: string, lang: string, signal: AbortSignal) => Promise<void>) | null;
  interruptVoiceSay?: ((taskId: string, req: VoiceInterruptRequest) => Promise<VoiceInterruptResponse | void>) | null;
  prewarmVoiceTask?: ((taskId: string) => Promise<VoicePrewarmResponse | void>) | null;
  warmupEndpoints?: ((opts: { signal: AbortSignal; warmTts: boolean; warmAsr: boolean }) => Promise<void> | void) | null;
  playEarcon?: ((kind: VoiceEarconKind) => void) | null;
  getPlaybackProgress?: (() => number) | null;
}

interface QueuedUtterance {
  pcm16k: Float32Array;
  inputMode: VoiceCallInputMode;
  interrupt: CapturedUtteranceInterrupt | null;
}

function isEditableKeyboardTarget(target: EventTarget | null): boolean {
  if (!target || typeof HTMLElement === 'undefined' || !(target instanceof HTMLElement)) {
    return false;
  }
  const tag = target.tagName;
  if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') return true;
  return Boolean(target.isContentEditable);
}

class VoiceCallController {
  private listeners = new Set<() => void>();
  private targets = new Map<string, VoiceCallTargetBinding>();
  private hooks: VoiceCallTestHooks = {};

  private snapshot: VoiceCallSnapshot = {
    active: false,
    phase: 'idle',
    taskId: null,
    scopeKey: null,
    inputMode: 'vad',
    pttPressed: false,
    muted: false,
    level: 0,
    speakingEventId: null,
  };

  private callGen = 0;
  private vad = new VoiceVadEngine();
  private earcons = new VoiceEarconController();
  private playback: VoiceTtsPlayback;

  // Shared streaming PCM capture handle & abort controllers
  private micStream: PcmCaptureHandle | null = null;
  private micAbort: AbortController | null = null;
  private warmupAbort: AbortController | null = null;

  // Capture / prewarm / reply coordination
  private userSpeaking = false;
  private activeCaptureInterrupt: CapturedUtteranceInterrupt | null = null;
  private activeCaptureMode: VoiceCallInputMode | null = null;
  private prewarmIssuedForTurn = false;
  private inflightPrewarm: { taskId: string; promise: Promise<unknown>; releaseScheduled: boolean } | null = null;
  private pttPrewarmTimer: ReturnType<typeof setTimeout> | null = null;

  // Bus reply deduplication for active Voice Call session
  private seenReplyIds = new Set<string>();
  private baselineReplySeq = 0;
  private utteranceQueue: QueuedUtterance[] = [];
  private processingUtterance = false;
  private handoffTaskId: string | null = null;
  private handoffBaselineSeq = 0;
  private handoffTimer: ReturnType<typeof setTimeout> | null = null;

  private globalKeysBound = false;

  constructor() {
    this.playback = new VoiceTtsPlayback({
      isCallActive: () => this.snapshot.active,
      getTaskId: () => this.snapshot.taskId,
      getSpeakingEventId: () => this.snapshot.speakingEventId,
      getPhase: () => this.snapshot.phase,
      isPreviewMode: () => this.isPreviewMode(),
      isUserCaptureOrTranscribeActive: () => this.isUserCaptureOrTranscribeActive(),
      getHooks: () => this.hooks,
      clearThinkingPulse: () => this.earcons.clearThinkingPulse(),
      onStateChange: (patch) => this.setSnapshot(patch),
    });

    voiceDictationController.registerBeforeStartHook(() => {
      if (this.snapshot.active) {
        this.stop();
      }
    });
  }

  private isPreviewMode(): boolean {
    if (typeof this.hooks.previewMode === 'boolean') return this.hooks.previewMode;
    return isPreview;
  }

  canUseVoiceCall(): boolean {
    if (this.isPreviewMode()) return true;
    if (this.hooks.hasMicSupport) return this.hooks.hasMicSupport();
    if (this.hooks.getUserMedia) return true;
    return hasAudioRecorderSupport();
  }

  private emit(): void {
    for (const fn of this.listeners) fn();
  }

  private setSnapshot(patch: Partial<VoiceCallSnapshot>): void {
    this.snapshot = { ...this.snapshot, ...patch };
    this.emit();
  }

  subscribe = (listener: () => void): (() => void) => {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };

  getSnapshot = (): VoiceCallSnapshot => this.snapshot;

  getCallGen = (): number => this.callGen;

  isCallGenActive(expectedGen?: number): boolean {
    if (!this.snapshot.active) return false;
    if (typeof expectedGen === 'number' && this.callGen !== expectedGen) return false;
    return true;
  }

  /**
   * Arms seamless handoff from a standalone composer (e.g. New Thread) to a destination task
   * before navigation unmounts the source composer, preserving the pre-send event seq watermark
   * so existing tasks (such as Hebi8) never replay historical bus_say bubbles.
   */
  prepareHandoff(taskId: string, baselineSeq = 0, expectedGen?: number): void {
    const nextTaskId = taskId.trim();
    if (!this.isCallGenActive(expectedGen) || !nextTaskId) return;
    if (this.snapshot.taskId && this.snapshot.taskId !== nextTaskId) return;
    if (this.handoffTaskId === nextTaskId || this.snapshot.taskId === nextTaskId) return;

    const nextBaseline = Math.max(0, baselineSeq);
    this.handoffTaskId = nextTaskId;
    this.handoffBaselineSeq = nextBaseline;
    this.seenReplyIds.clear();
    this.baselineReplySeq = nextBaseline;

    for (const binding of this.targets.values()) {
      if (!binding.disabled && binding.taskId === nextTaskId) {
        if (this.handoffTimer !== null) {
          clearTimeout(this.handoffTimer);
          this.handoffTimer = null;
        }
        this.handoffTaskId = null;
        this.handoffBaselineSeq = 0;
        this.setSnapshot({
          scopeKey: binding.scopeKey,
          taskId: nextTaskId,
        });
        return;
      }
    }

    this.setSnapshot({ taskId: nextTaskId });
  }

  registerTarget(binding: VoiceCallTargetBinding): () => void {
    this.targets.set(binding.scopeKey, binding);

    // Complete seamless handoff ONLY into a ready (non-disabled) destination target.
    if (
      this.snapshot.active &&
      this.handoffTaskId &&
      !binding.disabled &&
      binding.taskId &&
      binding.taskId === this.handoffTaskId
    ) {
      if (this.handoffTimer !== null) {
        clearTimeout(this.handoffTimer);
        this.handoffTimer = null;
      }
      this.handoffTaskId = null;
      if (this.handoffBaselineSeq > this.baselineReplySeq) {
        this.baselineReplySeq = this.handoffBaselineSeq;
      }
      this.handoffBaselineSeq = 0;
      this.setSnapshot({
        scopeKey: binding.scopeKey,
        taskId: binding.taskId,
      });
    }

    return () => {
      if (this.targets.get(binding.scopeKey) === binding) {
        this.targets.delete(binding.scopeKey);
        if (this.snapshot.active && this.snapshot.scopeKey === binding.scopeKey) {
          if (this.handoffTaskId) {
            if (this.handoffTimer !== null) clearTimeout(this.handoffTimer);
            this.handoffTimer = setTimeout(() => {
              this.handoffTimer = null;
              if (this.handoffTaskId) {
                this.handoffTaskId = null;
                this.handoffBaselineSeq = 0;
                this.stop();
              }
            }, 5000);
          } else {
            const awaitingOrSpeaking =
              this.snapshot.phase === 'thinking' ||
              this.snapshot.phase === 'speaking' ||
              this.snapshot.phase === 'transcribing' ||
              binding.isBusy();
            this.stop();
            if (!this.isPreviewMode() && typeof window !== 'undefined') {
              toast(
                awaitingOrSpeaking
                  ? '已离开当前会话，实时语音已挂断；新回复将通过系统通知提醒'
                  : '已离开当前会话，实时语音已自动挂断',
              );
            }
          }
        }
      }
    };
  }

  private ensureKeyListeners(): void {
    if (this.globalKeysBound || typeof window === 'undefined') return;
    window.addEventListener('keydown', this.handleWindowKeyDown, true);
    window.addEventListener('keyup', this.handleWindowKeyUp, true);
    this.globalKeysBound = true;
  }

  private removeKeyListeners(): void {
    if (!this.globalKeysBound || typeof window === 'undefined') return;
    window.removeEventListener('keydown', this.handleWindowKeyDown, true);
    window.removeEventListener('keyup', this.handleWindowKeyUp, true);
    this.globalKeysBound = false;
  }

  private handleWindowKeyDown = (e: KeyboardEvent): void => {
    if (!this.snapshot.active || e.isComposing) return;
    if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      this.stop();
      return;
    }
    if (
      this.snapshot.inputMode === 'ptt' &&
      e.code === 'Space' &&
      !e.repeat &&
      !e.metaKey &&
      !e.ctrlKey &&
      !e.altKey &&
      !isEditableKeyboardTarget(e.target)
    ) {
      e.preventDefault();
      this.setPttPressed(true);
    }
  };

  private handleWindowKeyUp = (e: KeyboardEvent): void => {
    if (!this.snapshot.active) return;
    if (this.snapshot.inputMode === 'ptt' && e.code === 'Space' && this.snapshot.pttPressed) {
      e.preventDefault();
      this.setPttPressed(false);
    }
  };

  private clearPttPrewarmTimer(): void {
    if (this.pttPrewarmTimer !== null) {
      clearTimeout(this.pttPrewarmTimer);
      this.pttPrewarmTimer = null;
    }
  }

  private releaseStandbyIfBound(taskId: string | null): void {
    if (!taskId) return;
    const wasPreview = this.isPreviewMode();
    const interruptFn = this.hooks.interruptVoiceSay;
    if (wasPreview && !interruptFn) return;
    const release = interruptFn ?? ((tid: string, body: VoiceInterruptRequest) => api.interruptVoiceSay(tid, body));
    const sendRelease = () => {
      void Promise.resolve(
        release(taskId, { eventId: '', heardBody: '', releaseStandby: true }),
      ).catch(() => {});
    };
    const inflight = this.inflightPrewarm;
    if (inflight && inflight.taskId === taskId) {
      if (inflight.releaseScheduled) return;
      inflight.releaseScheduled = true;
      void inflight.promise.finally(() => {
        // Never release standby if the user unmuted or redialed an active unmuted call on this task.
        if (this.snapshot.active && this.snapshot.taskId === taskId && !this.snapshot.muted) {
          return;
        }
        sendRelease();
      });
      return;
    }
    sendRelease();
  }

  private maybeTriggerPrewarm(expectedGen = this.callGen): void {
    if (
      this.callGen !== expectedGen ||
      !this.snapshot.active ||
      this.snapshot.phase !== 'listening' ||
      this.snapshot.muted ||
      this.prewarmIssuedForTurn
    ) {
      return;
    }
    const scopeKey = this.snapshot.scopeKey;
    const target = scopeKey ? this.targets.get(scopeKey) : undefined;
    const taskId = target?.taskId ?? this.snapshot.taskId;
    if (!target || target.disabled || !taskId || target.isBusy()) {
      return;
    }
    if (this.isPreviewMode() && !this.hooks.prewarmVoiceTask) {
      return;
    }
    this.prewarmIssuedForTurn = true;
    const prewarmFn = this.hooks.prewarmVoiceTask ?? ((tid: string) => api.prewarmVoiceTask(tid));
    const promise = Promise.resolve(prewarmFn(taskId))
      .catch(() => {})
      .finally(() => {
        if (this.inflightPrewarm?.promise === promise) {
          this.inflightPrewarm = null;
        }
      });
    this.inflightPrewarm = { taskId, promise, releaseScheduled: false };
  }

  private triggerEndpointWarmup(): void {
    if (this.isPreviewMode()) return;
    const vs = useWorkbenchStore.getState().voiceSettings;
    const warmTts = canUseExternalTts(vs);
    const warmAsr = vs?.provider === 'external' && Boolean(vs?.endpointUrl?.trim());
    if (!warmTts && !warmAsr) return;

    if (this.warmupAbort) {
      this.warmupAbort.abort();
    }
    const ctrl = new AbortController();
    this.warmupAbort = ctrl;

    if (this.hooks.warmupEndpoints) {
      void Promise.resolve(
        this.hooks.warmupEndpoints({ signal: ctrl.signal, warmTts, warmAsr }),
      ).catch(() => {});
      return;
    }

    // Keep unit tests that mock synthesizeSpeech/transcribeAudio isolated from implicit warmup calls.
    if (this.hooks.synthesizeSpeech || this.hooks.transcribeAudio) {
      return;
    }

    const locale = useWorkbenchStore.getState().orbitLocale ?? 'zh-CN';
    if (warmTts) {
      void api
        .synthesizeSpeech(
          {
            input: 'はい。',
            model: vs?.ttsModel || undefined,
            voice: vs?.ttsVoice || undefined,
          },
          ctrl.signal,
        )
        .catch(() => {});
    }
    if (warmAsr) {
      const silentWav = encodeWav16kMonoBlob(new Float32Array(MIN_UTTERANCE_SAMPLES));
      void api
        .transcribeAudio(silentWav, {
          language: localeToIso639(locale),
          provider: vs?.provider,
          signal: ctrl.signal,
        })
        .catch(() => {});
    }
  }

  setInputMode(mode: VoiceCallInputMode): void {
    if (this.snapshot.inputMode === mode) return;
    this.clearPttPrewarmTimer();
    this.vad.reset();
    this.userSpeaking = false;
    this.activeCaptureInterrupt = null;
    this.activeCaptureMode = null;
    this.setSnapshot({ inputMode: mode, pttPressed: false });
    this.playback.flushDeferredReplies();
  }

  toggleMute(): void {
    if (!this.snapshot.active) return;
    const nextMuted = !this.snapshot.muted;
    if (nextMuted) {
      this.clearPttPrewarmTimer();
      this.vad.reset();
      this.userSpeaking = false;
      this.activeCaptureInterrupt = null;
      this.activeCaptureMode = null;
      this.prewarmIssuedForTurn = false;
    } else if (this.inflightPrewarm && this.inflightPrewarm.taskId === this.snapshot.taskId) {
      this.prewarmIssuedForTurn = true;
    }
    this.setSnapshot({ muted: nextMuted, level: nextMuted ? 0 : this.snapshot.level, pttPressed: false });
    if (nextMuted) {
      this.releaseStandbyIfBound(this.snapshot.taskId);
      this.playback.flushDeferredReplies();
    }
  }

  setPttPressed(pressed: boolean): void {
    if (!this.snapshot.active || this.snapshot.inputMode !== 'ptt' || this.snapshot.muted) return;
    if (this.snapshot.pttPressed === pressed) return;
    if (pressed) {
      const myGen = this.callGen;
      this.earcons.clearThinkingPulse();
      this.userSpeaking = true;
      this.activeCaptureMode = 'ptt';
      if (this.playback.hasActivePlayback()) {
        this.activeCaptureInterrupt = this.playback.captureInterruptSnapshot();
        this.playback.stopPlayback();
      } else {
        this.activeCaptureInterrupt = null;
        if (this.snapshot.phase === 'thinking') {
          this.setSnapshot({ phase: 'listening' });
        }
      }
      this.setSnapshot({ pttPressed: true });
      this.clearPttPrewarmTimer();
      this.pttPrewarmTimer = setTimeout(() => {
        this.pttPrewarmTimer = null;
        if (this.callGen === myGen && this.snapshot.pttPressed) {
          this.maybeTriggerPrewarm(myGen);
        }
      }, this.hooks.pttPrewarmMs ?? PREWARM_SPEECH_MS);
      return;
    }
    this.clearPttPrewarmTimer();
    this.setSnapshot({ pttPressed: false });
    if (!this.vad.isCapturing()) {
      this.userSpeaking = false;
      this.activeCaptureInterrupt = null;
      this.activeCaptureMode = null;
      this.playback.flushDeferredReplies();
    }
  }

  private isUserCaptureOrTranscribeActive(): boolean {
    return (
      this.userSpeaking ||
      this.snapshot.pttPressed ||
      this.processingUtterance ||
      this.utteranceQueue.length > 0 ||
      this.snapshot.phase === 'transcribing'
    );
  }

  /** Transitions phase from thinking back to listening and re-arms voice prewarm when the bound task becomes idle. */
  notifyTaskIdle(taskId: string): void {
    if (!this.snapshot.active || !taskId || this.snapshot.taskId !== taskId) {
      return;
    }
    this.prewarmIssuedForTurn = false;
    if (this.snapshot.speakingEventId !== null || this.snapshot.phase !== 'thinking') {
      return;
    }
    this.earcons.clearThinkingPulse();
    this.setSnapshot({ phase: 'listening' });
  }

  /** Seeds already-visible bus_say replies and timeline seq watermark when entering Voice Mode so history is never auto-spoken. */
  seedExistingReplies(replies: readonly VoiceReplyCandidate[], baselineSeq = 0): void {
    this.seenReplyIds.clear();
    let maxSeq = Math.max(0, baselineSeq);
    for (const r of replies) {
      if (r.eventId) this.seenReplyIds.add(r.eventId);
      if (r.seq > maxSeq) maxSeq = r.seq;
    }
    this.baselineReplySeq = maxSeq;
  }

  /**
   * Observes bus_say(to="user") bubbles on a session timeline.
   * Only newly arriving non-late, non-interrupted bubbles in the ACTIVE Voice Mode session are auto-spoken.
   */
  observeBusReplies(taskId: string, replies: readonly VoiceReplyCandidate[]): void {
    if (!this.snapshot.active || !taskId || this.snapshot.taskId !== taskId) return;
    const vs = useWorkbenchStore.getState().voiceSettings;
    const locale = useWorkbenchStore.getState().orbitLocale ?? 'zh-CN';

    const fresh = [...replies]
      .filter(
        (r) =>
          !r.late &&
          !r.interrupted &&
          r.eventId &&
          !this.seenReplyIds.has(r.eventId) &&
          r.seq > this.baselineReplySeq,
      )
      .sort((a, b) => a.seq - b.seq);

    for (const r of fresh) {
      this.seenReplyIds.add(r.eventId);
      if (r.seq > this.baselineReplySeq) this.baselineReplySeq = r.seq;
      const spokenText = r.spoken?.trim() || undefined;
      const bodyText = r.text.trim();
      const script = spokenText || bodyText;
      if (!stripSpeakableMarkdown(script)) continue;
      const lang = spokenText
        ? detectSpeechLang(spokenText, locale, vs?.ttsSpokenLang)
        : detectSpeechLang(bodyText, locale);

      this.playback.enqueueIncomingReply({
        eventId: r.eventId,
        taskId,
        bodyText,
        spokenText,
        text: script,
        phase: r.phase,
        lang,
      });
    }
  }

  async start(scopeKey: string, initialReplies: readonly VoiceReplyCandidate[] = [], baselineSeq = 0): Promise<void> {
    const target = this.targets.get(scopeKey);
    if (!target || target.disabled) return;

    if (this.snapshot.active && this.snapshot.scopeKey === scopeKey) {
      return;
    }

    const dictPhase = voiceDictationController.getSnapshot().phase;
    if (dictPhase !== 'idle' && dictPhase !== 'listening' && dictPhase !== 'starting') {
      toast('请等待当前语音听写完成');
      return;
    }

    if (this.snapshot.active) {
      this.stop();
    }

    const myGen = ++this.callGen;
    if (dictPhase === 'listening') {
      await voiceDictationController.finish();
    } else if (dictPhase === 'starting') {
      await voiceDictationController.cancel();
    }

    if (this.callGen !== myGen) return;
    const latestTarget = this.targets.get(scopeKey);
    if (!latestTarget || latestTarget !== target || latestTarget.disabled) return;
    if (voiceDictationController.getSnapshot().phase !== 'idle') return;

    this.vad.reset();
    this.clearPttPrewarmTimer();
    this.userSpeaking = false;
    this.activeCaptureInterrupt = null;
    this.activeCaptureMode = null;
    this.prewarmIssuedForTurn = false;
    this.playback.resetErrorNotices();
    this.playback.clearDeferredReplies();
    this.utteranceQueue = [];
    this.processingUtterance = false;
    this.seedExistingReplies(initialReplies, baselineSeq);
    this.ensureKeyListeners();

    this.setSnapshot({
      active: true,
      phase: 'starting',
      scopeKey,
      taskId: latestTarget.taskId,
      pttPressed: false,
      muted: false,
      level: 0,
    });

    if (this.isPreviewMode()) {
      this.setSnapshot({ phase: 'listening', level: 0.18 });
      return;
    }

    const abortCtrl = new AbortController();
    this.micAbort = abortCtrl;
    try {
      const handle = await startPcmCaptureStream(
        {
          onFrame: (samples, sampleRate) => {
            if (this.callGen !== myGen || !this.snapshot.active) return;
            this.handleAudioFrame(myGen, samples, sampleRate);
          },
          onReset: () => {
            if (this.callGen === myGen) this.vad.reset();
          },
          onError: (_code, msg) => {
            if (this.callGen !== myGen) return;
            toast(msg, 'err');
            this.stop();
          },
        },
        {
          scriptBufferSize: 2048,
          signal: abortCtrl.signal,
          getUserMedia: this.hooks.getUserMedia ?? undefined,
          createAudioContext: this.hooks.createAudioContext ?? undefined,
        },
      );
      if (this.callGen !== myGen) {
        handle.cancel();
        return;
      }
      this.micStream = handle;
      this.setSnapshot({ phase: 'listening' });
      this.triggerEndpointWarmup();
    } catch (err) {
      if (this.callGen !== myGen) return;
      const msg = err instanceof Error ? err.message : '无法开启麦克风';
      toast(msg, 'err');
      this.stop();
    }
  }

  stop(releaseStandby = true): void {
    const prevTaskId = this.snapshot.active ? this.snapshot.taskId : null;

    this.callGen += 1;
    if (this.handoffTimer !== null) {
      clearTimeout(this.handoffTimer);
      this.handoffTimer = null;
    }
    this.handoffTaskId = null;
    this.handoffBaselineSeq = 0;
    this.clearPttPrewarmTimer();
    this.earcons.clearThinkingPulse();
    this.userSpeaking = false;
    this.activeCaptureInterrupt = null;
    this.activeCaptureMode = null;
    this.prewarmIssuedForTurn = false;
    this.playback.clearDeferredReplies();
    if (this.warmupAbort) {
      const ctrl = this.warmupAbort;
      this.warmupAbort = null;
      ctrl.abort();
    }
    this.teardownMicPipeline();
    this.playback.stopPlayback();
    this.removeKeyListeners();
    this.vad.reset();
    this.utteranceQueue = [];
    this.processingUtterance = false;
    this.seenReplyIds.clear();
    this.baselineReplySeq = 0;

    if (this.snapshot.active || this.snapshot.phase !== 'idle') {
      this.setSnapshot({
        active: false,
        phase: 'idle',
        taskId: null,
        scopeKey: null,
        pttPressed: false,
        muted: false,
        level: 0,
        speakingEventId: null,
      });
    }

    if (releaseStandby) {
      this.releaseStandbyIfBound(prevTaskId);
    }
  }

  /** Plays or stops a single Say bubble on demand (usable both inside and outside Voice Mode). */
  toggleSpeakMessage(item: {
    eventId: string;
    text: string;
    spoken?: string;
    taskId?: string | null;
    phase?: 'commentary' | 'final_answer';
    lang?: string;
  }): void {
    this.playback.toggleSpeakMessage(item);
  }

  /** Immediately interrupts active TTS audio, aborts prefetches, and clears queued speech (<100ms). */
  stopPlayback(): void {
    this.playback.stopPlayback();
  }

  private playEarcon(kind: VoiceEarconKind): void {
    this.earcons.play(kind, {
      previewMode: this.isPreviewMode(),
      getAudioContext: () => this.micStream?.getAudioContext() ?? null,
      hook: this.hooks.playEarcon,
    });
  }

  private startThinkingPulseTimer(myGen: number): void {
    this.earcons.startThinkingPulse({
      initialMs: this.hooks.thinkingPulseInitialMs,
      repeatMs: this.hooks.thinkingPulseRepeatMs,
      shouldFire: () =>
        this.callGen === myGen &&
        this.snapshot.active &&
        this.snapshot.phase === 'thinking' &&
        this.snapshot.speakingEventId === null,
      onPulse: () => this.playEarcon('thinking_pulse'),
    });
  }

  /** Feeds a synthetic PCM frame into the active Voice Call VAD pipeline (for tests or preview). */
  feedTestPcmFrame(samples: Float32Array, sampleRate = TARGET_SAMPLE_RATE): void {
    if (!this.snapshot.active) return;
    this.handleAudioFrame(this.callGen, samples, sampleRate);
  }

  private teardownMicPipeline(): void {
    if (this.micAbort) {
      const ctrl = this.micAbort;
      this.micAbort = null;
      ctrl.abort();
    }
    if (this.micStream) {
      const stream = this.micStream;
      this.micStream = null;
      stream.cancel();
    }
  }

  private handleAudioFrame(myGen: number, samples: Float32Array, sampleRate: number): void {
    if (this.callGen !== myGen || !this.snapshot.active) return;
    const wasUserSpeaking = this.userSpeaking;
    const priorInterrupt = this.activeCaptureInterrupt;
    const priorMode = this.activeCaptureMode;
    const isSpeaking = this.snapshot.speakingEventId !== null;
    const res = this.vad.pushFrame({
      samples,
      sampleRate,
      isSpeaking,
      mode: this.snapshot.inputMode,
      pttPressed: this.snapshot.pttPressed,
      muted: this.snapshot.muted,
    });

    if (Math.abs(res.level - this.snapshot.level) >= 0.025) {
      this.setSnapshot({ level: res.level });
    }

    if (res.utterance) {
      const interrupt = wasUserSpeaking
        ? (priorInterrupt ?? (!res.speechActive && res.bargeIn ? this.playback.captureInterruptSnapshot() : null))
        : (res.bargeIn || this.playback.hasActivePlayback() ? this.playback.captureInterruptSnapshot() : null);
      const inputMode = priorMode ?? this.snapshot.inputMode;
      if (res.speechActive) {
        this.earcons.clearThinkingPulse();
        this.userSpeaking = true;
        this.activeCaptureMode = this.snapshot.inputMode;
        if (res.bargeIn || this.playback.hasActivePlayback()) {
          this.activeCaptureInterrupt = this.playback.captureInterruptSnapshot();
          this.playback.stopPlayback();
        } else {
          this.activeCaptureInterrupt = null;
          if (this.snapshot.phase === 'thinking' && !this.processingUtterance) {
            this.setSnapshot({ phase: 'listening' });
          }
        }
      } else {
        if (res.bargeIn) this.playback.stopPlayback();
        this.userSpeaking = false;
        this.activeCaptureInterrupt = null;
        this.activeCaptureMode = null;
      }
      if (res.utterance.length >= MIN_UTTERANCE_SAMPLES) {
        this.utteranceQueue.push({ pcm16k: res.utterance, inputMode, interrupt });
        void this.drainUtteranceQueue(myGen);
      } else if (!res.speechActive) {
        this.playback.flushDeferredReplies();
      }
      return;
    }

    if (res.bargeIn) {
      this.earcons.clearThinkingPulse();
      this.activeCaptureInterrupt = this.playback.captureInterruptSnapshot();
      this.activeCaptureMode = this.snapshot.inputMode;
      this.userSpeaking = true;
      this.playback.stopPlayback();
    } else if (!wasUserSpeaking && res.speechActive) {
      this.earcons.clearThinkingPulse();
      this.activeCaptureMode = this.snapshot.inputMode;
      if (this.playback.hasActivePlayback()) {
        this.activeCaptureInterrupt = this.playback.captureInterruptSnapshot();
        this.playback.stopPlayback();
      } else {
        this.activeCaptureInterrupt = null;
        if (this.snapshot.phase === 'thinking') {
          this.setSnapshot({ phase: 'listening' });
        }
      }
      this.userSpeaking = true;
    } else {
      this.userSpeaking = res.speechActive;
    }

    if (res.speechActive && res.activeSpeechSamples >= PREWARM_SPEECH_SAMPLES) {
      this.maybeTriggerPrewarm(myGen);
    }

    if (wasUserSpeaking && !res.speechActive) {
      this.activeCaptureInterrupt = null;
      this.activeCaptureMode = null;
      this.userSpeaking = false;
      this.playback.flushDeferredReplies();
    }
  }

  private async drainUtteranceQueue(myGen: number): Promise<void> {
    if (this.processingUtterance) return;
    this.processingUtterance = true;
    try {
      while (this.utteranceQueue.length > 0 && this.callGen === myGen && this.snapshot.active) {
        const queued = this.utteranceQueue.shift()!;
        await this.processCommittedUtterance(myGen, queued);
      }
    } finally {
      if (this.callGen === myGen) {
        this.processingUtterance = false;
        this.playback.flushDeferredReplies();
      }
    }
  }

  private async processCommittedUtterance(myGen: number, queued: QueuedUtterance): Promise<void> {
    const scopeKey = this.snapshot.scopeKey;
    const target = scopeKey ? this.targets.get(scopeKey) : undefined;
    if (!target || target.disabled) return;

    const vs = useWorkbenchStore.getState().voiceSettings;
    const locale = useWorkbenchStore.getState().orbitLocale ?? 'zh-CN';
    const ctxInput = target.getContextInput?.() ?? {};
    const dictCtx = buildDictationContext({
      ...ctxInput,
      customVocabulary: ctxInput.customVocabulary ?? vs?.customVocabulary,
    });

    this.earcons.clearThinkingPulse();
    this.setSnapshot({ phase: 'transcribing', level: 0 });

    const blob = encodeWav16kMonoBlob(queued.pcm16k);
    const transcribeFn =
      this.hooks.transcribeAudio ?? ((b, opts) => api.transcribeAudio(b, opts));

    let transcript = '';
    try {
      const tr = await transcribeFn(blob, {
        language: localeToIso639(locale),
        prompt: dictCtx.prompt,
        provider: vs?.provider,
      });
      transcript = (tr.text ?? '').trim();
    } catch (err) {
      if (this.callGen !== myGen) return;
      toast(err instanceof Error ? err.message : '语音识别失败', 'err');
      this.setSnapshot({ phase: this.snapshot.speakingEventId ? 'speaking' : 'listening' });
      return;
    }

    if (this.callGen !== myGen || !this.snapshot.active) return;

    if (transcript && shouldRunVoicePolish(vs, this.isPreviewMode())) {
      const polishFn = this.hooks.polishAudioText ?? ((req) => api.polishAudioText(req));
      try {
        const polished = await polishFn({ text: transcript, context: dictCtx.prompt });
        if (this.callGen !== myGen || !this.snapshot.active) return;
        if (polished.text?.trim()) {
          transcript = polished.text.trim();
        }
      } catch {
        // Keep raw transcript if polish fails.
      }
    }

    if (this.callGen !== myGen || !this.snapshot.active) return;

    const classified = classifyVoiceUtterance(transcript, queued.inputMode);
    if (classified.action === 'stop_tts') {
      this.playEarcon('commit');
      const activeTarget = this.snapshot.scopeKey ? this.targets.get(this.snapshot.scopeKey) : undefined;
      const effectiveInterrupt = queued.interrupt ?? this.playback.captureInterruptSnapshot();
      this.playback.clearDeferredReplies();
      this.playback.stopPlayback();
      if (activeTarget?.getBaselineSeq) {
        const nextSeq = Math.max(0, activeTarget.getBaselineSeq());
        if (nextSeq > this.baselineReplySeq) this.baselineReplySeq = nextSeq;
      }
      if (effectiveInterrupt && activeTarget?.taskId && effectiveInterrupt.taskId === activeTarget.taskId) {
        const interruptFn =
          this.hooks.interruptVoiceSay ?? ((tid, req) => api.interruptVoiceSay(tid, req));
        try {
          await interruptFn(effectiveInterrupt.taskId, {
            eventId: effectiveInterrupt.eventId,
            heardBody: effectiveInterrupt.heardBody,
            ...(effectiveInterrupt.heardSpoken ? { heardSpoken: effectiveInterrupt.heardSpoken } : {}),
          });
          activeTarget.onVoiceInterrupted?.();
        } catch {
          // Best-effort truncation; local audio is already stopped.
        }
      }
      if (this.callGen === myGen && this.snapshot.active) {
        this.setSnapshot({ phase: 'listening' });
      }
      return;
    }
    if (classified.action === 'ignore') {
      // Preserve any live prewarmed standby turn for seamless reuse by the next utterance.
      if (this.callGen === myGen && this.snapshot.active) {
        this.setSnapshot({ phase: this.snapshot.speakingEventId ? 'speaking' : 'listening' });
      }
      return;
    }

    const activeTarget = this.snapshot.scopeKey ? this.targets.get(this.snapshot.scopeKey) : undefined;
    if (!activeTarget || activeTarget !== target || activeTarget.disabled) {
      return;
    }

    this.playEarcon('commit');
    const effectiveInterrupt = queued.interrupt ?? this.playback.captureInterruptSnapshot();
    this.playback.clearDeferredReplies();
    this.playback.resetErrorNotices();
    this.playback.stopPlayback();
    if (activeTarget.getBaselineSeq) {
      const nextSeq = Math.max(0, activeTarget.getBaselineSeq());
      if (nextSeq > this.baselineReplySeq) this.baselineReplySeq = nextSeq;
    }
    const voiceInterrupt: VoiceInterruptNote | undefined =
      effectiveInterrupt && activeTarget.taskId && effectiveInterrupt.taskId === activeTarget.taskId
        ? {
            eventId: effectiveInterrupt.eventId,
            heardBody: effectiveInterrupt.heardBody,
            ...(effectiveInterrupt.heardSpoken ? { heardSpoken: effectiveInterrupt.heardSpoken } : {}),
          }
        : undefined;

    this.setSnapshot({ phase: 'thinking' });
    this.startThinkingPulseTimer(myGen);
    let submitFailed = false;
    try {
      const submitRes = await activeTarget.onSubmitUtterance(classified.text, myGen, voiceInterrupt);
      if (this.callGen !== myGen || !this.snapshot.active) return;
      this.prewarmIssuedForTurn = false;
      const nextTaskId =
        typeof submitRes === 'string'
          ? submitRes.trim()
          : typeof submitRes === 'object' && submitRes
            ? submitRes.taskId.trim()
            : '';
      const nextBaselineSeq =
        typeof submitRes === 'object' && submitRes ? Math.max(0, submitRes.baselineSeq ?? 0) : 0;
      if (nextTaskId && !activeTarget.taskId) {
        this.prepareHandoff(nextTaskId, nextBaselineSeq, myGen);
      }
    } catch (err) {
      submitFailed = true;
      if (this.callGen !== myGen) return;
      this.prewarmIssuedForTurn = false;
      this.earcons.clearThinkingPulse();
      toast(err instanceof Error ? err.message : '语音发送失败', 'err');
    }

    if (submitFailed && this.callGen === myGen && this.snapshot.active && !this.snapshot.speakingEventId) {
      this.setSnapshot({ phase: 'listening' });
    }
  }

  setTestHooks(next: VoiceCallTestHooks): void {
    this.hooks = { ...this.hooks, ...next };
  }

  resetForTests(): void {
    this.stop(false);
    this.inflightPrewarm = null;
    this.targets.clear();
    this.hooks = {};
    this.playback.resetErrorNotices();
    this.snapshot = {
      active: false,
      phase: 'idle',
      taskId: null,
      scopeKey: null,
      inputMode: 'vad',
      pttPressed: false,
      muted: false,
      level: 0,
      speakingEventId: null,
    };
    this.emit();
  }
}

export const voiceCallController = new VoiceCallController();
