import type {
  AudioPolishResponse,
  AudioSpeechRequest,
  AudioTranscribeResponse,
  PromptAttachment,
  VoiceInterruptNote,
  VoiceInterruptRequest,
  VoiceInterruptResponse,
  VoicePrewarmResponse,
  VoiceProviderMode,
  VoiceStreamNote,
} from '../generated/protocol';
import { isPreview } from '../preview/mode';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { api } from './api';
import { hasAudioRecorderSupport, startPcmCaptureStream, type PcmCaptureHandle } from './audioRecorder';
import { localeToIso639, type DictationContextInput } from './dictationContext';
import { shouldForceDetailSurface } from './segments';
import { voiceDictationController } from './voiceDictation';
import { encodeWav16kMonoBlob } from './voiceDsp';
import { VoiceEarconController, type VoiceEarconKind } from './voice/earcons';
import {
  DEFAULT_BACKCHANNEL_DELAY_MS,
  SPECULATIVE_PREFIX_MIN_CJK,
  SPECULATIVE_PREFIX_MIN_WORDS,
  VoiceSpeculativeStream,
  joinVoiceClauses,
  meetsSpeculativePrefixThreshold,
  pickBackchannelPhrase,
} from './voice/speculativeStream';
import {
  canUseExternalTts,
  classifyVoiceUtterance,
  computeInterruptedSayPrefix,
  detectSpeechLang,
  splitSpokenSentences,
  stripSpeakableMarkdown,
  type InterruptedSayPrefix,
  type VoiceCallInputMode,
  type VoiceUtteranceClassification,
} from './voice/speechText';
import { VoiceTtsPlayback, type CapturedUtteranceInterrupt } from './voice/ttsPlayback';
import {
  CLAUSE_SILENCE_MS,
  EOT_SILENCE_MS,
  MIN_UTTERANCE_SAMPLES,
  PREWARM_SPEECH_MS,
  PREWARM_SPEECH_SAMPLES,
  TARGET_SAMPLE_RATE,
  VoiceVadEngine,
  type VoiceVadFrameInput,
  type VoiceVadFrameOutput,
  type VoiceVadOptions,
} from './voice/vadEngine';

export {
  CLAUSE_SILENCE_MS,
  DEFAULT_BACKCHANNEL_DELAY_MS,
  EOT_SILENCE_MS,
  SPECULATIVE_PREFIX_MIN_CJK,
  SPECULATIVE_PREFIX_MIN_WORDS,
  canUseExternalTts,
  classifyVoiceUtterance,
  computeInterruptedSayPrefix,
  detectSpeechLang,
  joinVoiceClauses,
  meetsSpeculativePrefixThreshold,
  pickBackchannelPhrase,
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
  VoiceVadOptions,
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
  rawAudioMode: boolean;
  pttPressed: boolean;
  muted: boolean;
  level: number;
  speakingEventId: string | null;
  liveTranscript: string;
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
    voiceStream?: VoiceStreamNote,
    attachments?: PromptAttachment[],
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

const nonInterruptibleReplyIdsByBatch = new WeakMap<readonly VoiceReplyCandidate[], ReadonlySet<string>>();

/**
 * Associates non-interruptible root `eventId`s (detail-only or forced-Detail via `shouldForceDetailSurface`,
 * including `editOf` promotions whose speakable candidate was filtered out) with a candidate batch.
 */
export function attachNonInterruptibleReplyIds(
  batch: readonly VoiceReplyCandidate[],
  ids: ReadonlySet<string>,
): void {
  if (ids.size > 0) {
    nonInterruptibleReplyIdsByBatch.set(batch, ids);
  }
}

export interface VoiceCallTestHooks {
  previewMode?: boolean | null;
  previewSpeakMs?: number;
  thinkingPulseInitialMs?: number;
  thinkingPulseRepeatMs?: number;
  backchannelDelayMs?: number;
  pttPrewarmMs?: number;
  hasMicSupport?: (() => boolean) | null;
  getUserMedia?: ((constraints: MediaStreamConstraints) => Promise<MediaStream>) | null;
  createAudioContext?: (() => AudioContext) | null;
  transcribeAudio?: ((blob: Blob, opts: { language?: string; prompt?: string; provider?: VoiceProviderMode; signal?: AbortSignal }) => Promise<AudioTranscribeResponse>) | null;
  polishAudioText?: ((req: { text: string; context?: string }) => Promise<AudioPolishResponse>) | null;
  uploadVoiceAudio?: ((wavBlob: Blob, filename: string) => Promise<PromptAttachment>) | null;
  synthesizeSpeech?: ((req: AudioSpeechRequest, signal?: AbortSignal) => Promise<Blob>) | null;
  playAudioBlob?: ((blob: Blob, signal: AbortSignal) => Promise<void>) | null;
  speakBrowser?: ((text: string, lang: string, signal: AbortSignal) => Promise<void>) | null;
  interruptVoiceSay?: ((taskId: string, req: VoiceInterruptRequest) => Promise<VoiceInterruptResponse | void>) | null;
  prewarmVoiceTask?: ((taskId: string) => Promise<VoicePrewarmResponse | void>) | null;
  warmupEndpoints?: ((opts: { signal: AbortSignal; warmTts: boolean; warmAsr: boolean }) => Promise<void> | void) | null;
  playEarcon?: ((kind: VoiceEarconKind) => void) | null;
  getPlaybackProgress?: (() => number) | null;
}

const RAW_AUDIO_STORAGE_KEY = 'orbit.voiceCall.rawAudio';

function readStoredRawAudioMode(): boolean {
  try {
    return typeof localStorage !== 'undefined' && localStorage.getItem(RAW_AUDIO_STORAGE_KEY) === '1';
  } catch {
    return false;
  }
}

function writeStoredRawAudioMode(enabled: boolean): void {
  try {
    if (typeof localStorage === 'undefined') return;
    if (enabled) localStorage.setItem(RAW_AUDIO_STORAGE_KEY, '1');
    else localStorage.removeItem(RAW_AUDIO_STORAGE_KEY);
  } catch {
    // Ignore storage quota / privacy mode errors.
  }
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
    rawAudioMode: readStoredRawAudioMode(),
    pttPressed: false,
    muted: false,
    level: 0,
    speakingEventId: null,
    liveTranscript: '',
  };

  private callGen = 0;
  private vad = new VoiceVadEngine();
  private earcons = new VoiceEarconController();
  private playback: VoiceTtsPlayback;
  private stream: VoiceSpeculativeStream;

  // Shared streaming PCM capture handle & abort controllers
  private micStream: PcmCaptureHandle | null = null;
  private micAbort: AbortController | null = null;
  private warmupAbort: AbortController | null = null;

  // Capture / prewarm / reply coordination
  private userSpeaking = false;
  private activeCaptureInterrupt: CapturedUtteranceInterrupt | null = null;
  private activeCaptureMode: VoiceCallInputMode | null = null;
  private prewarmIssuedForTurn = false;
  private inflightPrewarm: { taskId: string; promise: Promise<unknown>; releaseScheduled: boolean; forceRelease: boolean } | null = null;
  private pttPrewarmTimer: ReturnType<typeof setTimeout> | null = null;

  // Bus reply deduplication for active Voice Call session
  private seenReplyIds = new Set<string>();
  private nonInterruptibleReplyIds = new Set<string>();
  private baselineReplySeq = 0;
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
      isEventNonInterruptible: (id) => this.nonInterruptibleReplyIds.has(id),
      getHooks: () => this.hooks,
      clearThinkingPulse: () => this.earcons.clearThinkingPulse(),
      onStateChange: (patch) => this.setSnapshot(patch),
    });

    this.stream = new VoiceSpeculativeStream({
      isCallGenActive: (gen) => this.isCallGenActive(gen),
      isPreviewMode: () => this.isPreviewMode(),
      isRawAudioMode: () => this.snapshot.rawAudioMode,
      getPhase: () => this.snapshot.phase,
      getSpeakingEventId: () => this.snapshot.speakingEventId,
      getActiveTarget: () => (this.snapshot.scopeKey ? this.targets.get(this.snapshot.scopeKey) : undefined),
      getHooks: () => this.hooks,
      isUserCaptureOrTranscribeActive: () => this.isUserCaptureOrTranscribeActive(),
      hasActivePlayback: () => this.playback.hasActivePlayback(),
      captureInterruptSnapshot: () => this.playback.captureInterruptSnapshot(),
      isEventNonInterruptible: (id) => this.nonInterruptibleReplyIds.has(id),
      clearDeferredReplies: () => this.playback.clearDeferredReplies(),
      resetErrorNotices: () => this.playback.resetErrorNotices(),
      stopPlayback: () => this.playback.stopPlayback(),
      flushDeferredReplies: () => this.playback.flushDeferredReplies(),
      playEarcon: (kind) => this.playEarcon(kind),
      clearThinkingPulse: () => this.earcons.clearThinkingPulse(),
      startThinkingPulse: (gen) => this.startThinkingPulseTimer(gen),
      playEphemeralBackchannel: (text, lang) =>
        this.playback.enqueueEphemeralSpeech({ text, lang, taskId: this.snapshot.taskId }),
      cancelSpeculativeGate: () => this.releaseStandbyIfBound(this.snapshot.taskId, true),
      advanceBaselineSeq: (nextSeq) => {
        const clean = Math.max(0, nextSeq);
        if (clean > this.baselineReplySeq) this.baselineReplySeq = clean;
      },
      onPrewarmConsumed: () => {
        this.prewarmIssuedForTurn = false;
      },
      prepareHandoff: (taskId, baselineSeq, gen) => this.prepareHandoff(taskId, baselineSeq, gen),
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

  prepareHandoff(taskId: string, baselineSeq = 0, expectedGen?: number): void {
    const nextTaskId = taskId.trim();
    if (!this.isCallGenActive(expectedGen) || !nextTaskId) return;
    if (this.snapshot.taskId && this.snapshot.taskId !== nextTaskId) return;
    if (this.handoffTaskId === nextTaskId || this.snapshot.taskId === nextTaskId) return;

    const nextBaseline = Math.max(0, baselineSeq);
    this.handoffTaskId = nextTaskId;
    this.handoffBaselineSeq = nextBaseline;
    this.seenReplyIds.clear();
    this.nonInterruptibleReplyIds.clear();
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

  private releaseStandbyIfBound(taskId: string | null, force = false): void {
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
      if (force) inflight.forceRelease = true;
      if (inflight.releaseScheduled) return;
      inflight.releaseScheduled = true;
      void inflight.promise.finally(() => {
        if (!inflight.forceRelease && this.snapshot.active && this.snapshot.taskId === taskId && !this.snapshot.muted && !this.snapshot.rawAudioMode) {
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
      this.snapshot.rawAudioMode ||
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
    this.inflightPrewarm = { taskId, promise, releaseScheduled: false, forceRelease: false };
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

  setRawAudioMode(enabled: boolean): void {
    const next = Boolean(enabled);
    if (this.snapshot.rawAudioMode === next) return;
    writeStoredRawAudioMode(next);
    this.setSnapshot({ rawAudioMode: next });
    if (next && this.snapshot.active) {
      this.clearPttPrewarmTimer();
      this.prewarmIssuedForTurn = false;
      const target = this.snapshot.scopeKey ? this.targets.get(this.snapshot.scopeKey) : undefined;
      const taskId = target?.taskId ?? this.snapshot.taskId;
      if (taskId) {
        this.releaseStandbyIfBound(taskId, true);
      }
    }
  }

  toggleRawAudioMode(): void {
    this.setRawAudioMode(!this.snapshot.rawAudioMode);
  }

  setInputMode(mode: VoiceCallInputMode): void {
    if (this.snapshot.inputMode === mode) return;
    this.clearPttPrewarmTimer();
    this.stream.clearBackchannel();
    this.vad.reset();
    this.userSpeaking = false;
    this.activeCaptureInterrupt = null;
    this.activeCaptureMode = null;
    const hadPrefix = this.stream.abortActiveCapture();
    const nextPhase =
      this.snapshot.phase === 'transcribing' && !this.stream.hasOpenOrPendingWork()
        ? (this.snapshot.speakingEventId ? 'speaking' : 'listening')
        : this.snapshot.phase;
    this.setSnapshot({ inputMode: mode, pttPressed: false, liveTranscript: '', phase: nextPhase });
    if (hadPrefix) {
      this.releaseStandbyIfBound(this.snapshot.taskId, true);
    }
    this.playback.flushDeferredReplies();
  }

  toggleMute(): void {
    if (!this.snapshot.active) return;
    const nextMuted = !this.snapshot.muted;
    if (nextMuted) {
      this.clearPttPrewarmTimer();
      this.stream.reset();
      this.vad.reset();
      this.userSpeaking = false;
      this.activeCaptureInterrupt = null;
      this.activeCaptureMode = null;
      this.prewarmIssuedForTurn = false;
    } else if (this.inflightPrewarm && this.inflightPrewarm.taskId === this.snapshot.taskId) {
      this.prewarmIssuedForTurn = true;
    }
    const nextPhase =
      nextMuted && this.snapshot.phase === 'transcribing'
        ? (this.snapshot.speakingEventId ? 'speaking' : 'listening')
        : this.snapshot.phase;
    this.setSnapshot({
      muted: nextMuted,
      level: nextMuted ? 0 : this.snapshot.level,
      pttPressed: false,
      phase: nextPhase,
      ...(nextMuted ? { liveTranscript: '' } : {}),
    });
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
      this.stream.clearBackchannel();
      this.userSpeaking = true;
      this.activeCaptureMode = 'ptt';
      if (this.playback.hasActivePlayback()) {
        this.activeCaptureInterrupt = this.playback.captureInterruptSnapshot();
        this.playback.stopPlayback();
        this.playback.clearDeferredReplies();
      } else {
        this.activeCaptureInterrupt = null;
        if (this.snapshot.phase === 'thinking') {
          this.setSnapshot({ phase: 'listening' });
        }
      }
      this.stream.beginCapture(myGen, 'ptt', this.activeCaptureInterrupt);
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
      this.stream.abortActiveCaptureIfEmpty();
      this.playback.flushDeferredReplies();
    }
  }

  private isUserCaptureOrTranscribeActive(): boolean {
    return (
      this.userSpeaking ||
      this.snapshot.pttPressed ||
      this.stream.hasOpenOrPendingWork() ||
      this.snapshot.phase === 'transcribing'
    );
  }

  notifyTaskIdle(taskId: string): void {
    if (!this.snapshot.active || !taskId || this.snapshot.taskId !== taskId) {
      return;
    }
    this.prewarmIssuedForTurn = false;
    this.stream.clearBackchannel();
    if (this.snapshot.speakingEventId !== null || this.snapshot.phase !== 'thinking') {
      return;
    }
    this.earcons.clearThinkingPulse();
    this.setSnapshot({ phase: 'listening' });
  }

  seedExistingReplies(replies: readonly VoiceReplyCandidate[], baselineSeq = 0): void {
    this.seenReplyIds.clear();
    this.nonInterruptibleReplyIds.clear();
    const batchNonInterruptible = nonInterruptibleReplyIdsByBatch.get(replies);
    if (batchNonInterruptible) {
      for (const id of batchNonInterruptible) this.nonInterruptibleReplyIds.add(id);
    }
    let maxSeq = Math.max(0, baselineSeq);
    for (const r of replies) {
      if (r.eventId) {
        this.seenReplyIds.add(r.eventId);
        const bodyText = r.text.trim();
        if (!bodyText || shouldForceDetailSurface(bodyText)) {
          this.nonInterruptibleReplyIds.add(r.eventId);
        }
      }
      if (r.seq > maxSeq) maxSeq = r.seq;
    }
    this.baselineReplySeq = maxSeq;
  }

  observeBusReplies(taskId: string, replies: readonly VoiceReplyCandidate[]): void {
    if (!this.snapshot.active || !taskId || this.snapshot.taskId !== taskId) return;
    const vs = useWorkbenchStore.getState().voiceSettings;
    const locale = useWorkbenchStore.getState().orbitLocale ?? 'zh-CN';

    const batchNonInterruptible = nonInterruptibleReplyIdsByBatch.get(replies);
    const speakableNonInterruptibleIds = new Set<string>();
    const promotedNonInterruptibleIds = new Set<string>(batchNonInterruptible);
    for (const r of replies) {
      if (!r.eventId) continue;
      const bodyText = r.text.trim();
      const rawSpoken = r.spoken?.trim() || undefined;
      const spokenText = rawSpoken && !shouldForceDetailSurface(rawSpoken) ? rawSpoken : undefined;
      if (!bodyText || shouldForceDetailSurface(bodyText)) {
        promotedNonInterruptibleIds.add(r.eventId);
        if (spokenText) {
          speakableNonInterruptibleIds.add(r.eventId);
        }
      } else if (!batchNonInterruptible?.has(r.eventId)) {
        this.nonInterruptibleReplyIds.delete(r.eventId);
      }
    }
    for (const id of promotedNonInterruptibleIds) {
      this.nonInterruptibleReplyIds.add(id);
      if (this.activeCaptureInterrupt?.eventId === id) {
        this.activeCaptureInterrupt = null;
      }
      this.playback.markReplyNonInterruptible(id, {
        dropUnstarted: !speakableNonInterruptibleIds.has(id),
      });
    }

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
      const rawSpoken = r.spoken?.trim() || undefined;
      const spokenText = rawSpoken && !shouldForceDetailSurface(rawSpoken) ? rawSpoken : undefined;
      const bodyText = r.text.trim();
      const nonInterruptible = !bodyText || shouldForceDetailSurface(bodyText);
      if (!spokenText && nonInterruptible) continue;
      const script = spokenText || bodyText;
      if (!stripSpeakableMarkdown(script)) continue;
      this.stream.clearBackchannel();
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
        ...(nonInterruptible ? { nonInterruptible: true } : {}),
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
    this.stream.reset();
    this.clearPttPrewarmTimer();
    this.userSpeaking = false;
    this.activeCaptureInterrupt = null;
    this.activeCaptureMode = null;
    this.prewarmIssuedForTurn = false;
    this.playback.resetErrorNotices();
    this.playback.clearDeferredReplies();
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
      liveTranscript: '',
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
          scriptBufferSize: 512,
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
    this.stream.reset();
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
    this.seenReplyIds.clear();
    this.nonInterruptibleReplyIds.clear();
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
        liveTranscript: '',
      });
    }

    if (releaseStandby) {
      this.releaseStandbyIfBound(prevTaskId);
    }
  }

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
    const isSpeaking = this.snapshot.speakingEventId !== null || this.playback.hasActivePlayback();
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

    if (res.clause && res.clause.length >= MIN_UTTERANCE_SAMPLES) {
      const clauseMode = priorMode ?? this.snapshot.inputMode;
      const clauseInterrupt = wasUserSpeaking
        ? priorInterrupt
        : (res.bargeIn || this.playback.hasActivePlayback() ? this.playback.captureInterruptSnapshot() : null);
      this.stream.pushClause(myGen, res.clause, clauseMode, clauseInterrupt);
    }

    if (res.turnEnd) {
      const interrupt = wasUserSpeaking
        ? (priorInterrupt ?? (!res.speechActive && res.bargeIn ? this.playback.captureInterruptSnapshot() : null))
        : (res.bargeIn || this.playback.hasActivePlayback() ? this.playback.captureInterruptSnapshot() : null);
      const inputMode = priorMode ?? this.snapshot.inputMode;
      const finalPcm = res.utterance && res.utterance.length >= MIN_UTTERANCE_SAMPLES ? res.utterance : null;

      this.stream.finishTurn(myGen, finalPcm, inputMode, interrupt);

      if (res.speechActive) {
        this.earcons.clearThinkingPulse();
        this.stream.clearBackchannel();
        this.userSpeaking = true;
        this.activeCaptureMode = this.snapshot.inputMode;
        if (res.bargeIn || this.playback.hasActivePlayback()) {
          this.activeCaptureInterrupt = this.playback.captureInterruptSnapshot();
          this.playback.stopPlayback();
          this.playback.clearDeferredReplies();
        } else {
          this.activeCaptureInterrupt = null;
          if (this.snapshot.phase === 'thinking' && !this.stream.hasOpenOrPendingWork()) {
            this.setSnapshot({ phase: 'listening' });
          }
        }
        this.stream.beginCapture(myGen, this.activeCaptureMode, this.activeCaptureInterrupt);
      } else {
        if (res.bargeIn) {
          this.playback.stopPlayback();
          this.playback.clearDeferredReplies();
        }
        this.userSpeaking = false;
        this.activeCaptureInterrupt = null;
        this.activeCaptureMode = null;
      }
      return;
    }

    if (res.bargeIn) {
      this.earcons.clearThinkingPulse();
      this.stream.clearBackchannel();
      const snapped = this.playback.captureInterruptSnapshot();
      this.activeCaptureInterrupt = priorInterrupt ?? snapped;
      this.activeCaptureMode = priorMode ?? this.snapshot.inputMode;
      this.userSpeaking = true;
      this.playback.stopPlayback();
      this.playback.clearDeferredReplies();
      this.stream.beginCapture(myGen, this.activeCaptureMode, this.activeCaptureInterrupt);
    } else if (!wasUserSpeaking && res.speechActive) {
      this.earcons.clearThinkingPulse();
      this.stream.clearBackchannel();
      this.activeCaptureMode = this.snapshot.inputMode;
      if (this.playback.hasActivePlayback()) {
        this.activeCaptureInterrupt = this.playback.captureInterruptSnapshot();
        this.playback.stopPlayback();
        this.playback.clearDeferredReplies();
      } else {
        this.activeCaptureInterrupt = null;
        if (this.snapshot.phase === 'thinking') {
          this.setSnapshot({ phase: 'listening' });
        }
      }
      this.userSpeaking = true;
      this.stream.beginCapture(myGen, this.activeCaptureMode, this.activeCaptureInterrupt);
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
      this.stream.abortActiveCaptureIfEmpty();
      this.playback.flushDeferredReplies();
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
      rawAudioMode: false,
      pttPressed: false,
      muted: false,
      level: 0,
      speakingEventId: null,
      liveTranscript: '',
    };
    this.emit();
  }
}

export const voiceCallController = new VoiceCallController();
